package agentupgrade

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockingPush makes every push wait until released or cancelled, as a slow
// link would, counting the pushes per node.
type blockingPush struct {
	mu      sync.Mutex
	pushes  map[string]int
	release chan struct{}
}

func newBlockingPush(f *fixture) *blockingPush {
	b := &blockingPush{pushes: map[string]int{}, release: make(chan struct{})}
	f.tr.mu.Lock()
	f.tr.push = func(ctx context.Context) error {
		select {
		case <-b.release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.tr.onPushNode = func(uuid string) {
		b.mu.Lock()
		b.pushes[uuid]++
		b.mu.Unlock()
	}
	f.tr.mu.Unlock()
	return b
}

// waitPushes waits until each node's push has started: its claim has
// committed and its goroutine is inside the transfer, past the check that
// returns an attempt whose context already ended to the queue.
func (b *blockingPush) waitPushes(t *testing.T, uuids ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, uuid := range uuids {
		for b.count(uuid) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s's push never started", uuid)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

func (b *blockingPush) count(uuid string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pushes[uuid]
}

// reconcileOnly is one pass without waiting for the attempts it started.
func (f *fixture) reconcileOnly(t *testing.T, s *Service) {
	t.Helper()
	if err := s.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The nodes in flight drain at the same time: each drain runs on the
// goroutine of its own upgrade, so neither waits for the other's requests
// (ADR 0090 decision 6).
func TestNodesInFlightDrainAtTheSameTime(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 2)
	f.servesOn(t, "n2", "a2", 1)
	f.servesOn(t, "n4", "a4", 1)
	f.servesOn(t, "n3", "b3", 2)
	f.servesOn(t, "n5", "b5", 2)
	f.gw.setServed(f.deploymentID(1), true)
	f.gw.setServed(f.deploymentID(2), true)
	r := f.create(t, "three", []string{"n1", "n2", "n3"}, 0)
	f.firstNodeConfirmed(t, r.Record.ID, "n1")
	var together atomic.Bool
	giveUp := time.Now().Add(5 * time.Second)
	f.gw.mu.Lock()
	f.gw.inflight = func([]string) int {
		items, err := f.st.AgentUpgradeItems(r.Record.ID)
		if err != nil {
			return 1
		}
		draining := 0
		for _, i := range items {
			if i.Phase == "draining" {
				draining++
			}
		}
		if draining == 2 {
			together.Store(true)
		}
		if together.Load() || time.Now().After(giveUp) {
			return 0
		}
		time.Sleep(time.Millisecond)
		return 1
	}
	f.gw.mu.Unlock()
	f.tick(t)
	if !together.Load() {
		t.Fatal("the two drains never ran at the same time")
	}
	if p := f.phases(t, r.Record.ID); p["n2"] != "waiting_registration" || p["n3"] != "waiting_registration" {
		t.Fatalf("phases = %v; want both dispatched after their drains", p)
	}
}

// A slow transfer holds only its own slot: while one node's transfer is
// still going, the next passes give the free slots to the next nodes.
func TestASlowTransferHoldsOnlyItsOwnSlot(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 2)
	r := f.create(t, "four", nil, 0)
	f.firstNodeConfirmed(t, r.Record.ID, "n1")
	b := newBlockingPush(f)
	f.reconcileOnly(t, f.s)
	waitPhase(t, f, r.Record.ID, "n2", "transferring")
	waitPhase(t, f, r.Record.ID, "n3", "transferring")
	close(b.release)
	f.s.attempts.wait()
	f.confirm("n2")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); got != "n3,n4" {
		t.Fatalf("in flight = %q; want n4 in n2's slot beside n3", got)
	}
}

// When Run exits — leadership lost, the server stopping — every attempt's
// goroutine is cancelled and Run returns only after each one's last
// compare-and-set write: a push in progress ends with its context and is
// observed as server_stopped, a drain dispatches nothing, and nothing is
// pushed again (ADR 0090 decision 10).
func TestRunExitCancelsEveryAttemptAndWaitsForItsLastWrite(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 3)
	f.servesOn(t, "n4", "a4", 1)
	f.servesOn(t, "n5", "a5", 1)
	r := f.create(t, "four", []string{"n1", "n2", "n3", "n4"}, 0)
	f.firstNodeConfirmed(t, r.Record.ID, "n1")
	f.gw.setServed(f.deploymentID(1), true)
	f.gw.mu.Lock()
	f.gw.inflight = func([]string) int { return 1 }
	f.gw.mu.Unlock()
	b := newBlockingPush(f)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()
	waitPhase(t, f, r.Record.ID, "n4", "draining")
	// Cancel only once the pushes are under way: an attempt the cancel finds
	// between its claim and its push goes back to the queue instead.
	b.waitPushes(t, "n2", "n3")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	// The cancelled drain dispatched nothing: it stays draining for the next
	// leader's recovery, or a pass already under way puts it back in the
	// queue (decision 10); either way it was never sent.
	p := f.phases(t, r.Record.ID)
	if p["n2"] != "observing_recovery" || p["n3"] != "observing_recovery" || (p["n4"] != "draining" && p["n4"] != "queued") {
		t.Fatalf("phases = %v; want the pushes observed and the drain dispatching nothing", p)
	}
	if b.count("n4") != 0 || f.item(t, r.Record.ID, "n4").Reason == "server_stopped" {
		t.Fatalf("n4 pushed %d time(s), reason %q; a cancelled drain is sent nothing", b.count("n4"), f.item(t, r.Record.ID, "n4").Reason)
	}
	if i := f.item(t, r.Record.ID, "n2"); i.Reason != "server_stopped" {
		t.Fatalf("n2 = %+v; want it observed as server_stopped", i)
	}
	if f.gw.avoiding() != 0 || f.s.attempts.running(f.item(t, r.Record.ID, "n4").ID) {
		t.Fatal("Run left a preference or a goroutine behind")
	}
	// The next leader recovers the drain and observes the pushes: it sends
	// nothing again.
	f.gw.mu.Lock()
	f.gw.inflight = func([]string) int { return 0 }
	f.gw.mu.Unlock()
	next, err := f.restart(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.confirm("n2")
	f.confirm("n3")
	close(b.release)
	if err := next.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.count("n2") != 1 || b.count("n3") != 1 || b.count("n4") != 1 {
		t.Fatalf("pushes n2=%d n3=%d n4=%d; want each sent once, n4 after its drain was recovered", b.count("n2"), b.count("n3"), b.count("n4"))
	}
}

// In pull mode cancellation only ends the wait for the RPC's answer: the
// agent downloads on its own, and the outcome is observed through
// observing_recovery as usual (ADR 0090 decision 10).
func TestACancelledPullIsObservedThroughRecovery(t *testing.T) {
	f := newSlotsFixture(t, 1, false, 3)
	r := f.create(t, "pull", nil, 0)
	asked := make(chan struct{})
	f.tr.mu.Lock()
	f.tr.pull = func(ctx context.Context) error {
		close(asked)
		<-ctx.Done()
		return ctx.Err()
	}
	f.tr.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()
	<-asked
	cancel()
	<-done
	if i := f.item(t, r.Record.ID, "n1"); i.Phase != "observing_recovery" || i.Reason != "server_stopped" {
		t.Fatalf("n1 = %+v; want it observed after the cancelled pull", i)
	}
	// The agent downloaded meanwhile and comes back on the target.
	f.tr.set("n1", Connection{SessionID: "new-n1", Version: "target", Ready: true})
	next, err := f.restart(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if i := f.item(t, r.Record.ID, "n1"); i.Phase != "succeeded" {
		t.Fatalf("n1 = %+v; want the pull's outcome observed", i)
	}
}

// At most one goroutine per upgrade in a process (ADR 0090 decision 10): a
// pass that settles an upgrade first — unknown at its deadline — cancels its
// goroutine, whose own write then fails, so it drops the preference and
// exits; and claiming an upgrade that still has a goroutine here cancels
// that goroutine first.
func TestAtMostOneGoroutinePerUpgrade(t *testing.T) {
	t.Run("settled first", func(t *testing.T) {
		f := newSlotsFixture(t, 2, true, 3)
		f.servesOn(t, "n1", "a1", 1)
		f.servesOn(t, "n2", "a2", 1)
		f.gw.setServed(f.deploymentID(1), true)
		r := f.create(t, "one", []string{"n1"}, 0)
		b := newBlockingPush(f)
		f.reconcileOnly(t, f.s)
		i := waitPhase(t, f, r.Record.ID, "n1", "transferring")
		if !f.s.attempts.running(i.ID) || f.gw.avoiding() == 0 {
			t.Fatal("the transfer has no goroutine or no preference")
		}
		f.now = i.DeadlineAt.Add(time.Second)
		f.reconcileOnly(t, f.s)
		f.s.attempts.wait()
		if got := f.item(t, r.Record.ID, "n1"); got.Phase != "unconfirmed" || got.Reason != "confirmation_timeout" {
			t.Fatalf("n1 = %+v; want the pass's settlement to stand", got)
		}
		if f.s.attempts.running(i.ID) || f.gw.avoiding() != 0 || b.count("n1") != 1 {
			t.Fatalf("goroutine running=%v avoiding=%d pushes=%d; want it gone with its preference", f.s.attempts.running(i.ID), f.gw.avoiding(), b.count("n1"))
		}
	})
	t.Run("claimed again", func(t *testing.T) {
		f := newSlotsFixture(t, 1, true, 3)
		r := f.create(t, "one", nil, 0)
		item := f.item(t, r.Record.ID, "n1")
		var cancelled atomic.Bool
		f.s.attempts.start(context.Background(), item.ID, func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			cancelled.Store(true)
			return ctx.Err()
		}, func(error) {})
		f.tick(t)
		if !cancelled.Load() {
			t.Fatal("the claim did not end the upgrade's earlier goroutine first")
		}
		if got := f.item(t, r.Record.ID, "n1"); got.Phase != "waiting_registration" {
			t.Fatalf("n1 = %+v; want it dispatched", got)
		}
	})
}

// Two Services on one store, one leader at a time: when the leader's Run
// ends mid-batch and the other starts, the new one recovers before it
// dispatches, the platform's and the batch's occupancy are the same before
// and after, and nothing is pushed twice. The Service that is not leading
// never touches the batch.
func TestALeaderChangeMidBatchKeepsOccupancy(t *testing.T) {
	f := newSlotsFixture(t, 6, true, 3)
	r := f.create(t, "six", nil, 0)
	f.firstNodeConfirmed(t, r.Record.ID, "n1")
	b := newBlockingPush(f)
	follower, err := New(f.st.AgentUpgradeRepo(), f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()
	// The leader changes with the three transfers under way: an attempt the
	// cancel finds between its claim and its push goes back to the queue
	// instead, which is a different case (cancel_test.go).
	b.waitPushes(t, "n2", "n3", "n4")
	occupancy := func() (int, int) {
		t.Helper()
		holders, err := f.st.AgentUpgradeSlotHolders(f.s.heldSince())
		if err != nil {
			t.Fatal(err)
		}
		inRun := 0
		for _, h := range holders {
			if h.RunID == r.Record.ID && h.InFlight() {
				inRun++
			}
		}
		return len(holders), inRun
	}
	platform, batch := occupancy()
	cancel()
	<-done
	if p, q := occupancy(); p != platform || q != batch {
		t.Fatalf("occupancy %d/%d after the leader's exit; want %d/%d", p, q, platform, batch)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	done = make(chan struct{})
	go func() { defer close(done); follower.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if p, q := occupancy(); p != platform || q != batch {
		t.Fatalf("occupancy %d/%d under the new leader; want %d/%d", p, q, platform, batch)
	}
	if got := f.phases(t, r.Record.ID); got["n5"] != "queued" || got["n6"] != "queued" {
		t.Fatalf("phases = %v; the new leader took slots the batch still holds", got)
	}
	for _, n := range []string{"n2", "n3", "n4"} {
		if b.count(n) != 1 {
			t.Fatalf("%s pushed %d time(s); want once", n, b.count(n))
		}
	}
	f.confirm("n2")
	waitPhase(t, f, r.Record.ID, "n5", "transferring")
	cancel()
	<-done
}
