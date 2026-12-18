//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A source's published manifest and the non-secret trust-root files it
// lists are canonical copies, named by digest, on the source and on every
// member that received them. A member whose proof finds no copy of one,
// because the source published while the member could not take the push,
// fetches it by digest from those members and checks it, instead of waiting
// for the source's next full push; a member replacing a source that is gone
// gets its last published files this way (ADR 0148 decision 8). A fetch
// that fails leaves the proof to the verifier: a fetch no holder gave a
// verdict on leaves the proof unanswered, any other failure not ready.

// materialProofFetchTimeout is the one deadline of a proof's whole fetch
// step, every source's manifest and every file they list together, as a
// batch read is bounded; a variable so a test can shorten it.
var materialProofFetchTimeout = materialBatchTimeout

// materialProofFetch is one proof's fetch step. It asks only the members
// the proof's own grant returned, so it writes no grant of its own, and it
// writes the index rows of the copies it fetched or found unindexed in one
// write at its end (index).
type materialProofFetch struct {
	// parent is the proof's context; ctx is the step's, with its deadline.
	parent, ctx context.Context
	st          *store.Store
	bundle      *enrollmentBundle
	receiver    *materialReceiver
	expected    store.ClusterIdentity
	// members are the proof's granted members by ID, unrevoked at the
	// proof's read point.
	members map[uint64]store.ClusterTransportMember
	// verified are digests already confirmed indexed at their canonical path
	// and present on disk during this proof's fetch step, avoiding repeated
	// database and stat lookups across sources sharing the same trust roots.
	verified map[string]bool
	// unindexed are the copies this step holds without this member's index
	// row, by digest, with their paths.
	unindexed map[string]string
}

// newMaterialProofFetch starts a proof's fetch step over members, the
// proof's granted members; done ends its deadline.
func newMaterialProofFetch(ctx context.Context, st *store.Store, bundle *enrollmentBundle, receiver *materialReceiver, expected store.ClusterIdentity, members []store.ClusterTransportMember) (fetch *materialProofFetch, done func()) {
	stepCtx, cancel := context.WithTimeout(ctx, materialProofFetchTimeout)
	byID := make(map[uint64]store.ClusterTransportMember, len(members))
	for _, member := range members {
		byID[member.ID] = member
	}
	return &materialProofFetch{parent: ctx, ctx: stepCtx, st: st, bundle: bundle, receiver: receiver, expected: expected, members: byID, verified: map[string]bool{}, unindexed: map[string]string{}}, cancel
}

type fetchRowState uint8

const (
	fetchRowUnindexed fetchRowState = iota
	fetchRowCanonical
	fetchRowNonCanonical
)

// manifest makes sure this member holds the manifest pointer names and each
// non-secret file it lists. It answers whether it fetched any bytes, and the
// outcome of each fetch that did not serve, nil when none failed. Bytes at a
// copy's path that differ are not replaced here, as a receiver never
// replaces them, and a manifest that does not parse is not read further:
// that is for the verifier to judge.
func (f *materialProofFetch) manifest(pointer store.MaterialManifestRecord) (bool, error) {
	digest, size, source := pointer.Digest, pointer.Bytes, uint64(pointer.SourceMemberID)
	if f.st == nil || f.receiver == nil || !validMaterialDigest(digest) || size <= 0 || size > maxMaterialManifestBytes {
		return false, nil
	}
	fetched, err := f.ensure(digest, size, source)
	if err != nil {
		return fetched, fmt.Errorf("material manifest %s: %w", digest, err)
	}
	raw, ok := readVerifiedMaterialCopy(f.receiver, digest, size)
	if !ok {
		return fetched, nil
	}
	manifest, err := parseMaterialManifest(raw, f.expected, source, pointer.SourceKey)
	if err != nil {
		return fetched, nil
	}
	copied := copiedMaterialFiles(manifest)
	pendingDigests := make([]string, 0, len(copied))
	seen := make(map[string]struct{}, len(copied))
	for _, file := range copied {
		if !validMaterialDigest(file.SHA256) || file.Bytes <= 0 {
			continue
		}
		if f.verified[file.SHA256] {
			continue
		}
		if _, noted := f.unindexed[file.SHA256]; noted {
			continue
		}
		if _, dup := seen[file.SHA256]; dup {
			continue
		}
		seen[file.SHA256] = struct{}{}
		pendingDigests = append(pendingDigests, file.SHA256)
	}
	rowStates, ok := f.lookupRowStates(pendingDigests)
	if !ok {
		return fetched, nil
	}
	var errs []error
	for _, file := range copied {
		got, err := f.ensureWithRowState(file.SHA256, file.Bytes, source, rowStates[file.SHA256])
		fetched = fetched || got
		if err != nil {
			errs = append(errs, fmt.Errorf("%s material %s: %w", file.Class, file.SHA256, err))
		}
	}
	return fetched, errors.Join(errs...)
}

// lookupRowStates queries this member's replica index rows for digests in
// batches of 64 instead of one query per file. A store error leaves the
// decision to the authoritative verifier (ok=false), matching ensure.
func (f *materialProofFetch) lookupRowStates(digests []string) (map[string]fetchRowState, bool) {
	states := make(map[string]fetchRowState, len(digests))
	const batchSize = 64
	for start := 0; start < len(digests); start += batchSize {
		batch := digests[start:min(start+batchSize, len(digests))]
		rows, err := f.st.MaterialReplicasByDigests(f.ctx, int64(f.receiver.memberID), batch)
		if err != nil {
			return nil, false
		}
		classifyFetchReplicaRows(f.receiver.root, rows, states)
	}
	return states, true
}

func classifyFetchReplicaRows(root string, rows []store.MaterialReplica, states map[string]fetchRowState) {
	for _, row := range rows {
		if !validMaterialDigest(row.Digest) {
			continue
		}
		expectedPath := filepath.Join(root, row.Digest[:2], row.Digest)
		if _, exists := states[row.Digest]; exists || row.Path != expectedPath {
			states[row.Digest] = fetchRowNonCanonical
			continue
		}
		states[row.Digest] = fetchRowCanonical
	}
}

// ensure makes sure this member's canonical copy of digest is there,
// fetching it from the members that may hold it, source first, when there
// are no bytes at its path, and notes a copy without this member's index
// row for index. It answers whether it fetched the bytes.
func (f *materialProofFetch) ensure(digest string, size int64, source uint64) (bool, error) {
	if !validMaterialDigest(digest) || size <= 0 {
		return false, nil
	}
	if f.verified[digest] {
		return false, nil
	}
	if _, noted := f.unindexed[digest]; noted {
		return false, nil
	}
	path := filepath.Join(f.receiver.root, digest[:2], digest)
	rowErr := checkReceivedMaterialRow(f.ctx, f.st, f.receiver, digest, path)
	state := fetchRowCanonical
	switch {
	case errors.Is(rowErr, errMaterialNeverReceived):
		state = fetchRowUnindexed
	case rowErr != nil:
		state = fetchRowNonCanonical
	}
	return f.ensureWithRowState(digest, size, source, state)
}

func (f *materialProofFetch) ensureWithRowState(digest string, size int64, source uint64, state fetchRowState) (bool, error) {
	if !validMaterialDigest(digest) || size <= 0 {
		return false, nil
	}
	if f.verified[digest] {
		return false, nil
	}
	if _, noted := f.unindexed[digest]; noted {
		return false, nil
	}
	if state == fetchRowNonCanonical {
		return false, nil
	}
	unindexed := state == fetchRowUnindexed
	path := filepath.Join(f.receiver.root, digest[:2], digest)
	_, statErr := os.Lstat(path)
	missing := errors.Is(statErr, os.ErrNotExist)
	switch {
	case !unindexed && !missing:
		f.verified[digest] = true
		return false, nil
	case missing:
		// No row and no bytes, or a row whose bytes are gone (a lost copy):
		// both are fetched.
		if err := f.fetch(digest, size, source); err != nil {
			return false, err
		}
	case verifyMaterialFile(path, digest, size) != nil:
		// No row and other bytes at the path, which a receiver never
		// replaces: for the verifier.
		return false, nil
	}
	if unindexed {
		// The bytes without a row: a push whose index row was never
		// written, or the fetch just now.
		f.unindexed[digest] = path
	} else {
		f.verified[digest] = true
	}
	return missing, nil
}

// index writes this member's index rows of the copies the step holds
// without one, in one write, within the step's deadline.
func (f *materialProofFetch) index() error {
	if len(f.unindexed) == 0 {
		return nil
	}
	if err := f.st.RecordLocalMaterialReplicaReferences(f.ctx, f.receiver.memberID, f.unindexed); err != nil {
		return fmt.Errorf("index the fetched material: %w", err)
	}
	return nil
}

// readVerifiedMaterialCopy reads this member's canonical copy of digest when
// it is size bytes that hash to digest.
func readVerifiedMaterialCopy(receiver *materialReceiver, digest string, size int64) ([]byte, bool) {
	raw, err := os.ReadFile(filepath.Join(receiver.root, digest[:2], digest))
	if err != nil || int64(len(raw)) != size {
		return nil, false
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]) == digest
}

// materialConsumerPathMissing reports whether a non-secret file manifest
// lists has nothing at its consumer path under receiver's data directory:
// an install that a fetch or an earlier proof's failed install still owes.
// Different bytes there are a conflict, which installed_paths judges.
func materialConsumerPathMissing(receiver *materialReceiver, manifest materialManifest) bool {
	data := filepath.Dir(receiver.root)
	for _, file := range copiedMaterialFiles(manifest) {
		if !validMaterialConsumerPath(file.Class, file.Path) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(data, filepath.FromSlash(file.Path))); errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// materialProofInstallLogged installs a verified manifest this proof
// fetched for, or whose files are missing at their consumer paths. A
// failure is logged, not returned: installed_paths judges what is there,
// and the next proof installs again.
func materialProofInstallLogged(ctx context.Context, receiver *materialReceiver, manifest materialManifest, fetched bool, log *slog.Logger) {
	if !fetched && !materialConsumerPathMissing(receiver, manifest) {
		return
	}
	started := time.Now()
	if err := materializeReceivedManifest(ctx, receiver, manifest); err != nil {
		log.WarnContext(ctx, "material manifest not installed by the proof", "source", manifest.SourceMemberID, "took", time.Since(started), "error", err)
	}
}
