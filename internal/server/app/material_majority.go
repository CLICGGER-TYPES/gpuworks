//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A file that must survive the loss of any one member before anything refers
// to it (a batch file, ADR 0120 decision 1.1) is copied by its digest to the
// other members before the caller commits the row that names it: the same
// transfer, readback and receipts as the material pass (ADR 0115), without a
// manifest and without a reference in the database yet.

// holdMaterialOnMajority puts the size bytes at path, whose SHA-256 is
// digest, into this member's canonical copies and copies them to the other
// members until a majority, this member included, holds them. A member whose
// data directory would keep less than its free-space reserve refuses its
// copy (MATERIAL_RECEIVER_FULL) and counts as not holding it. The copies
// still under way when the majority is reached are stopped; the material
// pass brings the bytes to the rest. The error names each member that did
// not count and why.
func holdMaterialOnMajority(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, digest, path string, size int64, log *slog.Logger) error {
	self, localKey, expected, grant, err := materialSenderMembers(ctx, st, bundle)
	if err != nil {
		return err
	}
	source, err := keepLocalMaterialFile(ctx, dataDir, st, self, digest, path)
	if err != nil {
		return fmt.Errorf("keep the file in this member's material copies: %w", err)
	}
	single, gateErr := grant.MaterialCountingGate()
	if gateErr != nil {
		return gateErr
	}
	if single {
		return nil
	}
	peers, need := store.MaterialMajority(grant, self)
	confirmed := 0
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		member uint64
		err    error
	}
	answers := make(chan answer, len(peers))
	asked := 0
	for _, member := range peers {
		asked++
		go func() {
			answers <- answer{member.ID, copyMaterialToMember(ctx, st, bundle, expected, localKey, member, source, digest, size)}
		}()
	}
	var refused []string
	for ; asked > 0; asked-- {
		a := <-answers
		if a.err == nil {
			if confirmed++; confirmed >= need {
				return nil
			}
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if log != nil {
			log.WarnContext(ctx, "a control-plane member did not take a copy of a file", "member", a.member, "digest", digest, "bytes", size, "err", a.err)
		}
		refused = append(refused, fmt.Sprintf("%d: %v", a.member, a.err))
	}
	selfCounts := true
	counted := grant.Counted()
	voters := 0
	selfIsVoter := false
	for _, m := range counted {
		if m.Role == "voter" {
			voters++
			if m.ID == self {
				selfIsVoter = true
			}
		}
	}
	if voters >= 3 {
		selfCounts = selfIsVoter
	}
	held, needTotal, denom := confirmed, need, voters
	if voters < 3 {
		denom = len(counted)
	}
	if selfCounts {
		held++
		needTotal++
	}
	return fmt.Errorf("%d of %d members hold the file, %d needed: %s", held, denom, needTotal, strings.Join(refused, "; "))
}

// copyMaterialToMember has member hold the size bytes of digest that are at
// source on this member, and records its receipt under this member's grant
// for the group (ADR 0115). A receipt is a hint: the member's current bytes
// are probed before a copy is skipped.
func copyMaterialToMember(ctx context.Context, st *store.Store, bundle *enrollmentBundle, expected store.ClusterIdentity, localKey string, member store.ClusterTransportMember, source, digest string, size int64) error {
	if member.EnrollmentOrigin == "" {
		return fmt.Errorf("member %d has no HTTPS origin", member.ID)
	}
	client, err := memberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	hasReceipt, err := st.HasMaterialRemoteReceipt(ctx, digest, member.ID, size)
	if err != nil {
		return err
	}
	if !hasReceipt || probeRemoteMaterialReplica(ctx, client, member.EnrollmentOrigin, digest, size, member.ID) != nil {
		ack, err := sendMaterialReplicaChecked(ctx, client, member.EnrollmentOrigin, source, digest, member.ID, true)
		if err != nil {
			return err
		}
		if ack.Bytes != size {
			return errors.New("material receipt does not match the file's size")
		}
		if err := verifyRemoteMaterialReplica(ctx, client, member.EnrollmentOrigin, digest, size, member.ID); err != nil {
			return err
		}
	}
	return st.RecordVerifiedMaterialRemoteReceipts(ctx, expected, localKey, member,
		[]store.MaterialRemoteReceipt{{Digest: digest, MemberID: int64(member.ID), Bytes: size}})
}

// keepLocalMaterialFile puts the file at path, whose SHA-256 is digest, into
// this member's canonical material copies and indexes it, and answers the
// copy's path. A copy already there is checked, not replaced.
func keepLocalMaterialFile(ctx context.Context, dataDir string, st *store.Store, self uint64, digest, path string) (string, error) {
	receiver, err := localMaterialReceiver(dataDir, self)
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if _, err := receiver.receive(ctx, digest, file); err != nil {
		return "", err
	}
	copyPath := filepath.Join(receiver.root, digest[:2], digest)
	if err := st.RecordLocalMaterialReplicaReference(ctx, digest, self, copyPath); err != nil {
		return "", err
	}
	return copyPath, nil
}

// localMaterialReceiver is the receiver of this member's canonical material
// copies under dataDir, made when the directory is not there yet.
func localMaterialReceiver(dataDir string, self uint64) (*materialReceiver, error) {
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, err
	}
	root = filepath.Join(root, "material-replicas")
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return newMaterialReceiver(root, self)
}

// fetchMaterialToPath writes to path the size bytes whose SHA-256 is digest:
// from this member's canonical copy when it has them, or else from a member
// that may hold them (the receipts other members recorded and the copies
// members indexed, ADR 0120 decision 1.3), which it then keeps as its own
// canonical copy. The bytes are checked against the digest and size before
// they are kept. A *materialNotHeldError, which is errMaterialNotHeld, when no
// reachable member answered with them.
func fetchMaterialToPath(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, digest string, size int64, path string) error {
	canonical, err := fetchMaterialCopy(ctx, dataDir, st, bundle, digest, size, true)
	if err != nil {
		return err
	}
	return copyMaterialFile(canonical, path)
}

// fetchMaterialCopy makes sure this member's canonical copy holds the bytes
// whose SHA-256 is digest and answers its path: the copy it has, or the bytes
// of a member that may hold them, checked and indexed as this member's own
// copy. size is their length, or 0 when no row records it: the bytes are then
// checked against the digest alone, up to maxMaterialReplicaBytes. index
// false leaves the index row of fetched bytes to the caller, which writes
// many in one transaction (ADR 0148 decision 4).
func fetchMaterialCopy(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, digest string, size int64, index bool) (string, error) {
	route, ok := st.ClusterSessionRoute()
	if !ok {
		return "", errors.New("this member has no live cluster route")
	}
	receiver, err := localMaterialReceiver(dataDir, route.ID)
	if err != nil {
		return "", err
	}
	canonical := filepath.Join(receiver.root, digest[:2], digest)
	if size > 0 && verifyMaterialFile(canonical, digest, size) == nil {
		return canonical, nil
	}
	if size <= 0 {
		if info, err := os.Lstat(canonical); err == nil && info.Mode().IsRegular() && verifyMaterialFile(canonical, digest, info.Size()) == nil {
			return canonical, nil
		}
	}
	limit := size
	if limit <= 0 {
		limit = maxMaterialReplicaBytes
	}
	holders, err := st.MaterialHoldersWithPrefix(ctx, digest)
	if err != nil {
		return "", err
	}
	_, _, err = streamMaterialFromHolders(ctx, st, bundle, holders, limit, func(got string, body io.Reader, length int64) error {
		if got != digest || (size > 0 && length >= 0 && length != size) {
			return errors.New("the member answered with other bytes")
		}
		receipt, err := receiver.receive(ctx, digest, body)
		if err != nil {
			return err
		}
		if size > 0 && receipt.Bytes != size {
			return errors.New("the member answered with other bytes")
		}
		return nil
	})
	if err != nil {
		// Decision 8's outcome, naming each holder tried.
		return "", err
	}
	if !index {
		return canonical, nil
	}
	if err := st.RecordLocalMaterialReplicaReference(ctx, digest, route.ID, canonical); err != nil {
		return "", err
	}
	return canonical, nil
}

// materialNotHeldError is errMaterialNotHeld from fetchMaterialToPath, with
// the holders it knew of and each one it tried, other than this member, and
// why it did not count.
type materialNotHeldError struct {
	holders int
	tried   []string
}

func (e *materialNotHeldError) Error() string {
	return fmt.Sprintf("%v (holders %d; tried: %s)", errMaterialNotHeld, e.holders, strings.Join(e.tried, "; "))
}

func (e *materialNotHeldError) Unwrap() error { return errMaterialNotHeld }

// copyMaterialFile copies the canonical copy at source to path, which its
// caller owns: an atomic copy through a temp file beside path, not a link, so
// no concurrent reader sees a partial file and nothing written at path can
// change the canonical bytes.
func copyMaterialFile(source, path string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	out, err := os.CreateTemp(dir, ".material-fetch-*")
	if err != nil {
		return err
	}
	tmpName := out.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(0o640); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	renamed = true
	return nil
}
