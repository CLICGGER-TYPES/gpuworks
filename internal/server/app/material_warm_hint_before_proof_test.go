//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Actual pinned mTLS batch reads of an active proof and a warm hint meet on the
// same receiver. Only the release of the active proof's batch read there is
// controlled; the holder routes take no material grant (ADR 0148 decision 1),
// so the proof is held in flight on its read.
func TestWarmHintYieldsBeforeGrantBearingHTTP(t *testing.T) {
	f := newCandidateRemoteSetFixture(t, 7)
	st := f.store
	items := []materialBatchItem{f.put([]byte("warm-alpha")), f.put([]byte("warm-beta"))}
	// Published, so the holder routes serve them (ADR 0148 decision 1).
	f.publish(items)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newMaterialEligibility(time.Now, func(ctx context.Context) (bool, error) {
		err := verifyRemoteMaterialBatch(ctx, f.client, f.server.URL, items, f.memberID)
		return err == nil, err
	}, materialReproofInterval)
	if ready, err := e.Reprove(ctx); !ready || err != nil {
		t.Fatalf("real initial material proof: %v %v", ready, err)
	}
	before, err := st.ClusterAdmissionForVerifiedKey(ctx, f.clusterID, f.senderKey)
	if err != nil || before.MaterialGrantSequence != 0 {
		t.Fatalf("the initial proof's batch read took a material grant: %d %v", before.MaterialGrantSequence, err)
	}
	expected, err := st.ClusterIdentity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	held, release, proofDone, workerDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseProof := func() { releaseOnce.Do(func() { close(release) }) }
	var arrivals atomic.Int32
	hintArrived := make(chan struct{})
	f.mu.Lock()
	f.beforeServe = func(_ http.ResponseWriter, r *http.Request) bool {
		switch arrivals.Add(1) {
		case 1:
			// The renewal's batch read: the active proof stays in flight
			// until the test releases it.
			close(held)
			select {
			case <-release:
			case <-r.Context().Done():
				return true
			}
		case 2:
			close(hintArrived)
		}
		return false
	}
	f.mu.Unlock()
	proofErr := make(chan error, 1)
	go func() { defer close(proofDone); _, err := e.Reprove(ctx); proofErr <- err }()
	select {
	case <-held:
	case <-time.After(time.Second):
		releaseProof()
		t.Fatal("real proof did not reach the receiver")
	}
	yielded := make(chan struct{}, 1)
	workErr := make(chan error, 1)
	var checks, repairs atomic.Int32
	// The verified group then takes one fresh durable transport grant, as
	// the group grant of a real member does (ADR 0115). That grant is this
	// test's own call, not production code; the real number of group grants
	// is proven by TestNativeMaterialReceiptsShareOneGrantPerGroup and the
	// warm33 case of the native receipt hint test.
	groupGrant := func(ctx context.Context) error {
		_, _, err := st.GrantClusterTransportAdmissions(ctx, expected, f.senderKey)
		return err
	}
	go func() {
		defer close(workerDone)
		err := flushMaterialReceiptHintsWithYield(ctx, f.client, f.server.URL, f.memberID, items,
			func(materialBatchItem) error {
				checks.Add(1)
				return nil
			},
			func(materialBatchItem) error {
				repairs.Add(1)
				return errors.New("verified bytes unexpectedly entered repair")
			},
			func(waitCtx context.Context) error {
				select {
				case yielded <- struct{}{}:
				default:
				}
				return (&App{memberState: memberState{materialEligibility: e}}).yieldWarmMaterialBatch(waitCtx)
			})
		if err == nil && groupGrant(ctx) != nil {
			err = errors.New("fresh group grant denied")
		}
		workErr <- err
	}()
	t.Cleanup(func() { cancel(); releaseProof(); e.Stop(); <-proofDone; <-workerDone })
	select {
	case <-hintArrived:
		t.Error("warm hint reached HTTP while the active proof was in flight, before same-group yield")
	case <-yielded:
		select {
		case <-hintArrived:
			t.Error("warm hint bypassed the captured active proof after yield entry")
		case <-time.After(30 * time.Millisecond):
		}
	case <-time.After(time.Second):
		t.Error("neither real hint nor yield boundary was reached")
	}
	releaseProof()
	if err := <-proofErr; err != nil {
		t.Fatalf("real proof bytes/grant failed: %v", err)
	}
	if err := <-workErr; err != nil {
		t.Fatalf("warm verified bytes/group grant failed: %v", err)
	}
	if checks.Load() != 2 || repairs.Load() != 0 {
		t.Fatalf("verified file checks%d repairs%d", checks.Load(), repairs.Load())
	}
	after, err := st.ClusterAdmissionForVerifiedKey(ctx, f.clusterID, f.senderKey)
	if err != nil || after.MaterialGrantSequence != 1 {
		t.Fatalf("proof and hint reads granted nothing, the group grant once: %d %v", after.MaterialGrantSequence, err)
	}
	expectedReads := map[string]int{items[0].Digest: 3, items[1].Digest: 3}
	assertCandidateRemoteSetReads(t, f.takeRequests(), expectedReads)
}
