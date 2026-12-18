//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// admissionDir is a data directory whose canonical copies hold manifests.
type admissionDir struct {
	t         *testing.T
	root      string
	clusterID string
}

func newAdmissionDir(t *testing.T) *admissionDir {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, materialCopiesDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	return &admissionDir{t: t, root: root, clusterID: strings.Repeat("b", 32)}
}

// copyOf keeps raw as a canonical copy and answers its digest.
func (d *admissionDir) copyOf(raw []byte) string {
	d.t.Helper()
	digest := materialTestDigest(raw)
	dir := filepath.Join(d.root, materialCopiesDirectory, digest[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, digest), raw, 0o600); err != nil {
		d.t.Fatal(err)
	}
	return digest
}

// publication is source's manifest listing files as agent overrides, kept
// as a copy, and its pointer recorded at.
func (d *admissionDir) publication(source uint64, files []materialBatchItem, at time.Time) store.MaterialManifestRecord {
	d.t.Helper()
	key := fmt.Sprintf("%064x", source)
	raw, _ := agentOverrideManifestForTest(d.t, d.clusterID, source, key, files)
	digest := d.copyOf(raw)
	return store.MaterialManifestRecord{SourceMemberID: int64(source), ClusterID: d.clusterID, SourceKey: key, Digest: digest, Bytes: int64(len(raw)), RecordedAt: at}
}

func item(body []byte) materialBatchItem {
	return materialBatchItem{Digest: materialTestDigest(body), Bytes: int64(len(body))}
}

func copyKey(digest string) string { return path.Join(materialCopiesDirectory, digest[:2], digest) }

// scriptedReader answers each AdmittedMaterialManifests call with the next
// scripted answer; a call whose gate is set waits for it.
type scriptedReader struct {
	mu      sync.Mutex
	answers [][]store.MaterialManifestRecord
	gates   []chan struct{}
	calls   int
}

func (r *scriptedReader) AdmittedMaterialManifests(ctx context.Context, _ string) ([]store.MaterialManifestRecord, error) {
	r.mu.Lock()
	i := r.calls
	r.calls++
	answer := r.answers[i]
	var gate chan struct{}
	if i < len(r.gates) {
		gate = r.gates[i]
	}
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return answer, ctx.Err()
}

func newAdmissionCache(t *testing.T, root string) *materialdigest.Cache {
	t.Helper()
	cache, err := materialdigest.New(root, materialdigest.Options{Window: 15 * time.Second, Renewal: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	return cache
}

// The admission set is the trust-root entries of the current publications,
// every source's (this member's own included): each one's canonical copy
// and consumer path. A manifest of another version, as a pointer may still
// name right after an upgrade, and one this member holds no valid copy of,
// contribute nothing; their files are read on each use, like the data tier.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDigestAdmissionListsTheCurrentTrustRootEntries$'
func TestDigestAdmissionListsTheCurrentTrustRootEntries(t *testing.T) {
	d := newAdmissionDir(t)
	a, b, c := []byte("agent override a"), []byte("agent override b"), []byte("agent override c")
	own := d.publication(7, []materialBatchItem{item(a)}, time.Now())
	other := d.publication(11, []materialBatchItem{item(b)}, time.Now())

	// Another version: canonical JSON that the parser refuses.
	_, older := agentOverrideManifestForTest(t, d.clusterID, 12, fmt.Sprintf("%064x", 12), []materialBatchItem{item(c)})
	older.Version = materialManifestVersion - 1
	raw, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	oldDigest := d.copyOf(raw)
	oldPointer := store.MaterialManifestRecord{SourceMemberID: 12, ClusterID: d.clusterID, SourceKey: older.SourceKey, Digest: oldDigest, Bytes: int64(len(raw))}
	// No copy of this one.
	missing := store.MaterialManifestRecord{SourceMemberID: 13, ClusterID: d.clusterID, SourceKey: fmt.Sprintf("%064x", 13), Digest: materialTestDigest([]byte("absent")), Bytes: 6}

	keys := materialDigestKeys(d.root, d.clusterID, []store.MaterialManifestRecord{own, other, oldPointer, missing})
	want := map[string]int64{
		copyKey(item(a).Digest): int64(len(a)), "dl/000-" + item(a).Digest: int64(len(a)),
		copyKey(item(b).Digest): int64(len(b)), "dl/000-" + item(b).Digest: int64(len(b)),
	}
	if len(keys) != len(want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	for key, size := range want {
		if keys[key] != size {
			t.Fatalf("keys = %v, want %v", keys, want)
		}
	}
}

// Reads replace the set by their start alone: a slow prefetch that started
// before a proof's read and returns after it is dropped; a source whose
// recorded time steps backward does not stop a later read replacing the
// set; a source removed from a later read leaves the set without blocking
// it.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDigestAdmissionOrdersReadsByTheirStart$'
func TestDigestAdmissionOrdersReadsByTheirStart(t *testing.T) {
	d := newAdmissionDir(t)
	cache := newAdmissionCache(t, d.root)
	now := time.Now()
	v1, v2, v3 := []byte("hostkeys v1"), []byte("hostkeys v2"), []byte("hostkeys v3")
	older := d.publication(11, []materialBatchItem{item(v1)}, now)
	newer := d.publication(11, []materialBatchItem{item(v2)}, now.Add(time.Second))
	removed := d.publication(12, []materialBatchItem{item(bytes.Repeat([]byte("r"), 9))}, now)
	backward := d.publication(11, []materialBatchItem{item(v3)}, now.Add(-time.Hour))

	gate := make(chan struct{})
	reader := &scriptedReader{
		answers: [][]store.MaterialManifestRecord{{older, removed}, {newer, removed}, {backward}},
		gates:   []chan struct{}{gate},
	}
	prefetch := make(chan error, 1)
	go func() { prefetch <- admitMaterialDigests(t.Context(), reader, nil, cache, d.clusterID) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		reader.mu.Lock()
		started := reader.calls
		reader.mu.Unlock()
		if started == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the prefetch's read never started")
		}
		time.Sleep(time.Millisecond)
	}
	if err := admitMaterialDigests(t.Context(), reader, nil, cache, d.clusterID); err != nil {
		t.Fatal(err)
	}
	close(gate)
	if err := <-prefetch; err != nil {
		t.Fatal(err)
	}
	if !cache.Admitted(copyKey(item(v2).Digest)) || cache.Admitted(copyKey(item(v1).Digest)) {
		t.Fatal("the earlier, slower read replaced the newer one's set")
	}
	if !cache.Admitted(copyKey(item(bytes.Repeat([]byte("r"), 9)).Digest)) {
		t.Fatal("source 12 missing before its removal")
	}

	// The publisher's clock stepped back an hour, and source 12 is gone.
	if err := admitMaterialDigests(t.Context(), reader, nil, cache, d.clusterID); err != nil {
		t.Fatal(err)
	}
	if !cache.Admitted(copyKey(item(v3).Digest)) || cache.Admitted(copyKey(item(v2).Digest)) {
		t.Fatal("a read whose pointer time stepped back did not replace the set")
	}
	if cache.Admitted(copyKey(item(bytes.Repeat([]byte("r"), 9)).Digest)) {
		t.Fatal("the removed source's entries stayed")
	}
}

// The recent manifests a holder keeps (ADR 0148 decision 1) are admitted
// with the current ones, and reading them takes nothing as recent.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDigestAdmissionTakesTheRecentManifests$'
func TestDigestAdmissionTakesTheRecentManifests(t *testing.T) {
	d := newAdmissionDir(t)
	cache := newAdmissionCache(t, d.root)
	v1, v2 := []byte("hostkeys v1"), []byte("hostkeys v2")
	old := d.publication(11, []materialBatchItem{item(v1)}, time.Now())
	current := d.publication(11, []materialBatchItem{item(v2)}, time.Now())
	holders := &materialHolders{}
	holders.noteRecent([]store.MaterialManifestRecord{old})
	reader := &scriptedReader{answers: [][]store.MaterialManifestRecord{{current}}}
	if err := admitMaterialDigests(t.Context(), reader, holders, cache, d.clusterID); err != nil {
		t.Fatal(err)
	}
	if !cache.Admitted(copyKey(item(v1).Digest)) || !cache.Admitted(copyKey(item(v2).Digest)) {
		t.Fatal("the recent manifest's entries were not admitted")
	}
	holders.mu.Lock()
	recent := len(holders.recent[11])
	holders.mu.Unlock()
	if recent != 1 {
		t.Fatalf("the admission read took %d manifests as recent, want the 1 a request did", recent)
	}
}

// Two sources that publish one consumer path with files of different
// lengths: the path is left out of the set, whichever order the pointers
// come in, so the set does not flip between proofs; the canonical copies,
// one per digest, stay.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDigestAdmissionLeavesOutAPathListedWithTwoLengths$'
func TestDigestAdmissionLeavesOutAPathListedWithTwoLengths(t *testing.T) {
	d := newAdmissionDir(t)
	short, long := []byte("override"), []byte("a longer override")
	first := d.publication(11, []materialBatchItem{item(short)}, time.Now())
	shared := "dl/000-" + item(short).Digest
	_, other := agentOverrideManifestForTest(t, d.clusterID, 12, fmt.Sprintf("%064x", 12), []materialBatchItem{item(long)})
	other.Files[0].Path = shared
	raw, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	second := store.MaterialManifestRecord{SourceMemberID: 12, ClusterID: d.clusterID, SourceKey: other.SourceKey, Digest: d.copyOf(raw), Bytes: int64(len(raw))}
	want := map[string]int64{copyKey(item(short).Digest): int64(len(short)), copyKey(item(long).Digest): int64(len(long))}
	for _, order := range [][]store.MaterialManifestRecord{{first, second}, {second, first}} {
		keys := materialDigestKeys(d.root, d.clusterID, order)
		if _, listed := keys[shared]; listed || len(keys) != len(want) {
			t.Fatalf("keys = %v, want %v without %s", keys, want, shared)
		}
		for key, size := range want {
			if keys[key] != size {
				t.Fatalf("keys = %v, want %v", keys, want)
			}
		}
	}
}
