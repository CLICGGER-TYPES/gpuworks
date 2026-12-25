//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Cold start, as the holder answers it. The holder's cache is empty and its
// prefetch has not read the large copy yet. The holder's probe then waits
// out its wait and gets ErrPending (TestColdStartAnswersNothingUntilThePrefetchIsRead
// in the cache's package), which the HEAD route answers as it answers every
// cache result without a verdict: 503 verification-interrupted. Here the
// route's answer is given for the prefetch's duration by the same function,
// since a real read cannot be held open from this package. While it lasts,
// the prover's large probe casts no vote and is not a missing copy, the
// proof reads nothing back, and the replication round neither resends the
// file nor counts a transfer. Once the prefetch has read the copy, the same
// probe is answered from the holder's table and the proof completes (ADR
// 0109 decision 10, amendment of 2026-12-12).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestColdHolderGivesNoVoteUntilItsPrefetchHasRead$'
func TestColdHolderGivesNoVoteUntilItsPrefetchHasRead(t *testing.T) {
	if !materialDigestNoVerdict(materialdigest.ErrPending) {
		t.Fatal("ErrPending is not a result without a verdict")
	}
	f := newCandidateRemoteSetFixture(t, 7)
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	body := bytes.Repeat([]byte("L"), int(maxMaterialBatchBytes)+1)
	large := f.put(body)
	small := f.put([]byte("material beside a large copy"))
	pointer, manifest := f.source(11, []materialBatchItem{large, small})
	cache := holderDigestCache(t, f, clock.Now)
	rel := filepath.Join(materialCopiesDirectory, large.Digest[:2], large.Digest)
	if !cache.Admitted(rel) || cache.Stats().Entries != 0 {
		t.Fatalf("the holder's cache is not cold with the copy admitted: %+v", cache.Stats())
	}
	var cold atomic.Bool
	cold.Store(true)
	f.mu.Lock()
	f.beforeServe = func(w http.ResponseWriter, r *http.Request) bool {
		if cold.Load() && r.Method == http.MethodHead {
			refuseMaterialTransferInterrupted(w, large.Digest)
			return true
		}
		return false
	}
	f.mu.Unlock()
	pointers := map[uint64]store.MaterialManifestRecord{11: pointer}
	manifests := map[uint64]materialManifest{11: manifest}

	for i := range 3 {
		err := verifyCandidateRemoteMaterialSetsWithProgress(t.Context(), f.client, f.server.URL, pointers, manifests, 7, func() {})
		if err == nil || !peerUnreachable(err) {
			t.Fatalf("proof %d during the prefetch: %v, want an unreachable peer", i, err)
		}
		if voted, voteErr := materialPeerVote(err); voted || voteErr != nil || peerUnansweredReasonOf(err) == string(peerHoldsNoCopy) {
			t.Fatalf("proof %d during the prefetch voted=%v voteErr=%v reason=%q", i, voted, voteErr, peerUnansweredReasonOf(err))
		}
		for _, request := range f.takeRequests() {
			if len(request) == 1 && request[0].Digest == large.Digest && request[0].Bytes == 0 {
				t.Fatalf("proof %d read the large copy back during the prefetch", i)
			}
		}
	}

	if err := f.store.RecordMaterialRemoteReceipt(t.Context(), large.Digest, 7, large.Bytes); err != nil {
		t.Fatal(err)
	}
	transfers := 0
	transferred, err := ensureRemoteMaterialReplica(t.Context(), f.store, f.client, f.server.URL, filepath.Join(f.root, large.Digest[:2], large.Digest), large.Digest, large.Bytes, 7, func() { transfers++ })
	if transferred || transfers != 0 || err == nil || !peerUnreachable(err) {
		t.Fatalf("replication during the prefetch: transferred=%v transfers=%d err=%v, want no verdict and no resend", transferred, transfers, err)
	}
	if requests := f.takeRequests(); len(requests) != 1 || requests[0][0].Bytes != -1 {
		t.Fatalf("replication during the prefetch sent %v, want the one HEAD", requests)
	}

	// The prefetch reads the copy; the HEAD route answers again.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := cache.Digest(ctx, rel, large.Bytes); err != nil {
		t.Fatal(err)
	}
	cold.Store(false)
	reads := cache.Stats().Reads
	if err := verifyCandidateRemoteMaterialSetsWithProgress(t.Context(), f.client, f.server.URL, pointers, manifests, 7, func() {}); err != nil {
		t.Fatalf("proof after the prefetch: %v", err)
	}
	if s := cache.Stats(); s.Reads != reads || s.Hits == 0 {
		t.Fatalf("the holder's answer after the prefetch read again: %+v (reads before %d)", s, reads)
	}
	transferred, err = ensureRemoteMaterialReplica(t.Context(), f.store, f.client, f.server.URL, filepath.Join(f.root, large.Digest[:2], large.Digest), large.Digest, large.Bytes, 7, func() { transfers++ })
	if transferred || transfers != 0 || err != nil {
		t.Fatalf("replication after the prefetch: transferred=%v transfers=%d err=%v", transferred, transfers, err)
	}
}
