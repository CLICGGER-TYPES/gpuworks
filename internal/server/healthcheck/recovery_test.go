package healthcheck

import (
	"context"
	"sync"
	"testing"
	"time"
)

// fakeReadiness answers Ready from what the test set; a deployment it was
// told nothing about is not ready, one marked unknown cannot be told.
type fakeReadiness struct {
	mu      sync.Mutex
	ready   map[uint]bool
	unknown map[uint]bool
	asked   int
}

func (r *fakeReadiness) Ready(id uint) (ready, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked++
	if r.unknown[id] {
		return false, false
	}
	return r.ready[id], true
}

func (r *fakeReadiness) set(id uint, ready bool) {
	r.mu.Lock()
	r.ready[id] = ready
	r.mu.Unlock()
}

// countingSource counts its listings: a recovery pass reads none.
type countingSource struct {
	fakeSource
	listed int
}

func (s *countingSource) Targets(ctx context.Context) ([]Target, error) {
	s.mu.Lock()
	s.listed++
	s.mu.Unlock()
	return s.fakeSource.Targets(ctx)
}

func (s *countingSource) listings() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listed
}

func newRecoveringChecker(src Source, send *fakeSender, ready Readiness) *Checker {
	c := New(src, send, ready)
	c.now = send.clock.now
	c.concurrency = 1
	return c
}

func recoverPass(c *Checker) {
	c.Recover(context.Background())
	c.Wait()
}

func (f *fakeSender) reply(id uint, r Reply) {
	f.mu.Lock()
	f.replies[id] = r
	f.mu.Unlock()
}

// The ticket's case (GWKS-628): the node under a deployment's only replica
// is gone for a round, so the check fails with none ready. When the replica
// is ready again the checker does not wait out the minute: its next
// recovery pass checks once more, and the result is the real one. Until
// then the result says it came with no replica ready.
func TestAReplicaComingBackIsCheckedAgainOnce(t *testing.T) {
	clock := &fakeClock{t: time.UnixMilli(0)}
	send := &fakeSender{clock: clock, replies: map[uint]Reply{1: {HTTPStatus: 503, Message: "node offline"}}}
	src := &countingSource{fakeSource: fakeSource{targets: []Target{{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: time.Minute, Active: true}}}}
	ready := &fakeReadiness{ready: map[uint]bool{}}
	c := newRecoveringChecker(src, send, ready)
	round(c)
	if h := c.Health(1); h.Status != StatusFailed || !h.AwaitingReplica {
		t.Fatalf("failed with none ready: %+v", h)
	}

	recoverPass(c)
	if send.count() != 1 {
		t.Fatalf("still none ready, yet %d checks were sent", send.count())
	}

	ready.set(1, true)
	send.reply(1, Reply{HTTPStatus: 200, InstanceUUID: "i-1"})
	recoverPass(c)
	if send.count() != 2 {
		t.Fatalf("a replica came back and %d checks were sent, want 2", send.count())
	}
	if send.sent[1].path != "/v1/chat/completions" {
		t.Errorf("the check again posted to %q", send.sent[1].path)
	}
	if h := c.Health(1); h.Status != StatusOK || h.AwaitingReplica || len(h.Recent) != 2 {
		t.Fatalf("after the check again: %+v", h)
	}

	recoverPass(c)
	recoverPass(c)
	if send.count() != 2 {
		t.Errorf("checked again %d times for one recovery", send.count()-1)
	}
	if src.listings() != 1 {
		t.Errorf("recovery passes listed the targets: %d listings", src.listings())
	}
}

// A replica that is ready while its engine answers 500 is no recovery: the
// failure is the deployment's real health now and waits for the next round.
func TestAFailureWithAReplicaReadyWaitsForTheNextRound(t *testing.T) {
	clock := &fakeClock{t: time.UnixMilli(0)}
	send := &fakeSender{clock: clock, replies: map[uint]Reply{1: {HTTPStatus: 500, Message: "engine error"}}}
	src := &fakeSource{targets: []Target{{DeploymentID: 1, Kind: KindChat, Threshold: time.Minute, Active: true}}}
	ready := &fakeReadiness{ready: map[uint]bool{1: true}}
	c := newRecoveringChecker(src, send, ready)
	round(c)
	if h := c.Health(1); h.Status != StatusFailed || h.AwaitingReplica {
		t.Fatalf("failed with a replica ready: %+v", h)
	}
	recoverPass(c)
	if send.count() != 1 {
		t.Errorf("checked again with nothing come back: %d checks", send.count())
	}
}

// No replica, from the gateway or because the deployment was stopped, is a
// result a replica becoming ready contradicts; the check again goes to the
// path the last round listed.
func TestNoReplicaIsCheckedAgainWhenOneIsReady(t *testing.T) {
	clock := &fakeClock{t: time.UnixMilli(0)}
	send := &fakeSender{clock: clock, replies: map[uint]Reply{1: {NoReplica: true}, 2: {HTTPStatus: 200}}}
	src := &fakeSource{targets: []Target{
		{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: time.Minute, Active: true},
		{DeploymentID: 2, Kind: KindEmbeddings, Path: "/v1/embeddings", Threshold: time.Minute},
	}}
	ready := &fakeReadiness{ready: map[uint]bool{}}
	c := newRecoveringChecker(src, send, ready)
	round(c)
	for _, id := range []uint{1, 2} {
		if h := c.Health(id); h.Status != StatusNoReplica || !h.AwaitingReplica {
			t.Fatalf("deployment %d: %+v", id, h)
		}
	}
	// Asked once, after the gateway's reply; a stopped deployment sends
	// nothing and has nothing to ask about.
	if ready.asked != 1 {
		t.Errorf("readiness asked %d times on the round, want 1", ready.asked)
	}

	send.reply(1, Reply{HTTPStatus: 200})
	ready.set(1, true)
	ready.set(2, true)
	recoverPass(c)
	recoverPass(c)
	// One on the round (a stopped deployment is sent nothing there), then
	// each once again.
	if send.count() != 3 {
		t.Fatalf("sent %d checks, want 1 on the round and both checked again once", send.count())
	}
	paths := map[uint]string{}
	for _, s := range send.sent {
		paths[s.id] = s.path
	}
	if paths[2] != "/v1/embeddings" {
		t.Errorf("the started deployment was checked at %q", paths[2])
	}
	for _, id := range []uint{1, 2} {
		if h := c.Health(id); h.Status != StatusOK || h.AwaitingReplica {
			t.Errorf("deployment %d after the check again: %+v", id, h)
		}
	}
}

// Where readiness cannot be told, nothing is checked early and a failure
// does not say it came with none ready: the round stays the only check.
func TestUnknownReadinessLeavesTheRoundAsTheOnlyCheck(t *testing.T) {
	clock := &fakeClock{t: time.UnixMilli(0)}
	send := &fakeSender{clock: clock, replies: map[uint]Reply{1: {HTTPStatus: 503}, 2: {NoReplica: true}}}
	src := &fakeSource{targets: []Target{
		{DeploymentID: 1, Kind: KindChat, Threshold: time.Minute, Active: true},
		{DeploymentID: 2, Kind: KindChat, Threshold: time.Minute, Active: true},
	}}
	ready := &fakeReadiness{ready: map[uint]bool{}, unknown: map[uint]bool{1: true, 2: true}}
	c := newRecoveringChecker(src, send, ready)
	round(c)
	if h := c.Health(1); h.Status != StatusFailed || h.AwaitingReplica {
		t.Errorf("failed, readiness unknown: %+v", h)
	}
	recoverPass(c)
	if send.count() != 2 {
		t.Errorf("checked early with readiness unknown: %d checks", send.count())
	}

	none := newRecoveringChecker(src, send, nil)
	round(none)
	recoverPass(none)
	if send.count() != 4 {
		t.Errorf("a checker without readiness checked early: %d checks", send.count())
	}
}

// A deployment that leaves the list forgets its record with its results:
// a replica of it coming back is checked by nobody.
func TestATurnedOffDeploymentIsNotCheckedAgain(t *testing.T) {
	clock := &fakeClock{t: time.UnixMilli(0)}
	send := &fakeSender{clock: clock, replies: map[uint]Reply{1: {NoReplica: true}}}
	src := &fakeSource{targets: []Target{{DeploymentID: 1, Kind: KindChat, Threshold: time.Minute, Active: true}}}
	ready := &fakeReadiness{ready: map[uint]bool{}}
	c := newRecoveringChecker(src, send, ready)
	round(c)
	src.mu.Lock()
	src.targets = nil
	src.mu.Unlock()
	round(c)
	ready.set(1, true)
	recoverPass(c)
	if send.count() != 1 {
		t.Errorf("a deployment no longer listed was checked again: %d checks", send.count())
	}
	c.mu.Lock()
	left := len(c.records)
	c.mu.Unlock()
	if left != 0 {
		t.Errorf("%d records left after the deployment left the list", left)
	}
}

// Run makes the recovery passes between its rounds.
func TestRunChecksARecoveredReplicaBeforeTheNextRound(t *testing.T) {
	clock := &fakeClock{t: time.UnixMilli(0)}
	send := &fakeSender{clock: clock, replies: map[uint]Reply{1: {NoReplica: true}}}
	src := &fakeSource{targets: []Target{{DeploymentID: 1, Kind: KindChat, Threshold: time.Minute, Active: true}}}
	ready := &fakeReadiness{ready: map[uint]bool{}}
	c := newRecoveringChecker(src, send, ready)
	c.interval, c.recoverEvery = time.Hour, time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for c.Health(1).Status != StatusNoReplica {
		if time.Now().After(deadline) {
			t.Fatal("the first round did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	send.reply(1, Reply{HTTPStatus: 200})
	ready.set(1, true)
	for c.Health(1).Status != StatusOK {
		if time.Now().After(deadline) {
			t.Fatalf("not checked again before the next round: %+v after %d checks", c.Health(1), send.count())
		}
		time.Sleep(time.Millisecond)
	}
}

// The gateway can find no replica to send a check to while readiness says
// one is ready: its picker leaves out replicas the readiness does not (a
// draining one, a PD role it cannot pair). That no_replica is the gateway's
// word now, not a replica that went away, so it is not waited on: no early
// check, and it reads as it is (GWKS-628 review).
func TestNoReplicaWhileOneIsReadyIsNotWaitedOn(t *testing.T) {
	clock := &fakeClock{t: time.UnixMilli(0)}
	send := &fakeSender{clock: clock, replies: map[uint]Reply{1: {NoReplica: true}}}
	src := &fakeSource{targets: []Target{{DeploymentID: 1, Kind: KindChat, Threshold: time.Minute, Active: true}}}
	ready := &fakeReadiness{ready: map[uint]bool{1: true}}
	c := newRecoveringChecker(src, send, ready)
	round(c)
	if h := c.Health(1); h.Status != StatusNoReplica || h.AwaitingReplica {
		t.Fatalf("no replica with one ready: %+v", h)
	}
	recoverPass(c)
	recoverPass(c)
	if send.count() != 1 {
		t.Errorf("checked again %d times while the gateway and readiness disagree", send.count()-1)
	}
}

// GWKS-1108: right after leader takeover, a probe rejected by the gateway with
// DATA_LANE_UNAVAILABLE (no live agent session or detached data lane on this
// member) must not be recorded as a service failure; it awaits a ready replica
// with no failure added to Recent, and once the node registers the recovery
// pass immediately rechecks and records ok. A genuine engine 503 still records
// failed.
func TestDataLaneUnavailableAwaitsReplicaAndRechecks(t *testing.T) {
	t.Run("no_live_session_then_registers", func(t *testing.T) {
		clock := &fakeClock{t: time.UnixMilli(1_000)}
		send := &fakeSender{clock: clock, replies: map[uint]Reply{
			1: {DataLaneUnavailable: true, HTTPStatus: 503, Message: "open proxy tunnel: data lane unavailable: node n-1 has no live agent session"},
		}}
		src := &countingSource{fakeSource: fakeSource{targets: []Target{
			{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: time.Minute, Active: true},
		}}}
		ready := &fakeReadiness{ready: map[uint]bool{}}
		c := newRecoveringChecker(src, send, ready)
		round(c)

		h := c.Health(1)
		if h.Status != StatusNoReplica || !h.AwaitingReplica || len(h.Recent) != 0 {
			t.Fatalf("after DATA_LANE_UNAVAILABLE with no session: %+v; want no_replica awaiting with empty Recent", h)
		}

		// Still offline: recovery pass does not re-probe yet.
		recoverPass(c)
		if send.count() != 1 {
			t.Fatalf("re-probed while node still offline: sent %d checks", send.count())
		}

		// Node registers on the new leader: next recovery pass checks immediately.
		ready.set(1, true)
		send.reply(1, Reply{HTTPStatus: 200, InstanceUUID: "i-1"})
		recoverPass(c)
		if send.count() != 2 {
			t.Fatalf("sent %d checks after node registered, want 2", send.count())
		}
		h = c.Health(1)
		if h.Status != StatusOK || h.AwaitingReplica || len(h.Recent) != 1 || h.Recent[0].Status != StatusOK {
			t.Fatalf("after recovery check: %+v; want ok with 1 ok probe and no prior failure", h)
		}
	})

	t.Run("ctrl_online_data_lane_detached_rechecks_without_failure", func(t *testing.T) {
		clock := &fakeClock{t: time.UnixMilli(2_000)}
		send := &fakeSender{clock: clock, replies: map[uint]Reply{
			1: {DataLaneUnavailable: true, HTTPStatus: 503, Message: "open proxy tunnel: data lane unavailable: node n-1 data lane did not reattach"},
		}}
		src := &fakeSource{targets: []Target{
			{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: time.Minute, Active: true},
		}}
		// Ctrl session is already online, only the data lane has not attached yet.
		ready := &fakeReadiness{ready: map[uint]bool{1: true}}
		c := newRecoveringChecker(src, send, ready)
		round(c)

		h := c.Health(1)
		if h.Status != StatusNoReplica || !h.AwaitingReplica || len(h.Recent) != 0 {
			t.Fatalf("after detached data lane: %+v; want no_replica awaiting with empty Recent", h)
		}

		send.reply(1, Reply{HTTPStatus: 200, InstanceUUID: "i-1"})
		recoverPass(c)
		h = c.Health(1)
		if h.Status != StatusOK || h.AwaitingReplica || len(h.Recent) != 1 {
			t.Fatalf("after data lane attached: %+v; want ok with 1 probe", h)
		}
	})

	t.Run("genuine_engine_503_still_fails", func(t *testing.T) {
		clock := &fakeClock{t: time.UnixMilli(3_000)}
		send := &fakeSender{clock: clock, replies: map[uint]Reply{
			1: {HTTPStatus: 503, InstanceUUID: "i-1", Message: "engine overloaded"},
		}}
		src := &fakeSource{targets: []Target{
			{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: time.Minute, Active: true},
		}}
		ready := &fakeReadiness{ready: map[uint]bool{1: true}}
		c := newRecoveringChecker(src, send, ready)
		round(c)

		h := c.Health(1)
		if h.Status != StatusFailed || h.AwaitingReplica || len(h.Recent) != 1 || h.Recent[0].Status != StatusFailed {
			t.Fatalf("genuine engine 503: %+v; want failed with 1 failed probe", h)
		}
	})
}
