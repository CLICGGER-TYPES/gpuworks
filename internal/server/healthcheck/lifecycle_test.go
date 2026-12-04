package healthcheck

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func lifecycleChecker(ready Readiness, targets []Target, replies map[uint]Reply) (*Checker, *fakeSource, *fakeSender) {
	clock := &fakeClock{t: time.UnixMilli(1_000_000)}
	source := &fakeSource{targets: targets}
	send := &fakeSender{clock: clock, replies: replies, gates: map[uint]chan struct{}{}}
	checker := New(source, send, ready)
	checker.now = clock.now
	return checker, source, send
}

func hasLifecycleProbe(c *Checker, id uint) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.inflight[id]
	return ok
}

func setLifecycleGate(send *fakeSender, id uint, gate chan struct{}) {
	send.mu.Lock()
	defer send.mu.Unlock()
	if gate == nil {
		delete(send.gates, id)
	} else {
		send.gates[id] = gate
	}
}

func sentLifecycleIDs(send *fakeSender) []uint {
	send.mu.Lock()
	defer send.mu.Unlock()
	ids := make([]uint, len(send.sent))
	for i := range send.sent {
		ids[i] = send.sent[i].id
	}
	return ids
}

func TestInvalidatedProbeIsCanceledBeforeReenable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		target := Target{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute, Active: true}
		c, src, send := lifecycleChecker(nil, []Target{target}, map[uint]Reply{1: {HTTPStatus: 200, InstanceUUID: "i-1"}})
		gate := make(chan struct{})
		var release sync.Once
		releaseGate := func() { release.Do(func() { close(gate) }) }
		defer func() {
			releaseGate()
			c.Wait()
		}()

		c.Start(ctx)
		c.Wait()
		if h := c.Health(1); h.Status != StatusOK || len(h.Recent) != 1 {
			t.Fatalf("initial health = %+v, want one successful probe", h)
		}

		setLifecycleGate(send, 1, gate)
		c.Start(ctx)
		synctest.Wait()
		if send.count() != 2 {
			t.Fatalf("held probe count = %d, want 2", send.count())
		}

		src.mu.Lock()
		src.targets = nil
		src.mu.Unlock()
		c.Start(ctx)
		synctest.Wait()
		if hasLifecycleProbe(c, 1) {
			t.Error("probe remained in flight after its disabled target canceled it")
		}
		if h := c.Health(1); h.Status != StatusOff {
			t.Errorf("disabled health = %+v, want off", h)
		}

		src.mu.Lock()
		src.targets = []Target{target}
		src.mu.Unlock()
		c.Start(ctx)
		synctest.Wait()
		if send.count() != 3 {
			t.Errorf("probe count after re-enable = %d, want a fresh probe after cancellation", send.count())
		}
		if h := c.Health(1); h.Status != StatusPending || len(h.Recent) != 0 {
			t.Errorf("re-enabled health while fresh probe is held = %+v, want pending with empty history", h)
		}

		releaseGate()
		c.Wait()
		if h := c.Health(1); h.Status != StatusOK || len(h.Recent) != 1 {
			t.Errorf("health after fresh probe = %+v, want one successful probe", h)
		}
	})
}

func TestStoppedDeploymentCancelsInFlightRecoveryProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		target := Target{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute, Active: true}
		ready := &fakeReadiness{ready: map[uint]bool{}}
		c, src, send := lifecycleChecker(ready, []Target{target}, map[uint]Reply{1: {HTTPStatus: 503, Message: "node offline"}})
		gate := make(chan struct{})
		var release sync.Once
		releaseGate := func() { release.Do(func() { close(gate) }) }
		defer func() {
			releaseGate()
			c.Wait()
		}()

		c.Start(ctx)
		c.Wait()
		if h := c.Health(1); h.Status != StatusFailed || !h.AwaitingReplica || len(h.Recent) != 1 {
			t.Fatalf("initial health = %+v, want failed with one recorded check awaiting a replica", h)
		}

		setLifecycleGate(send, 1, gate)
		send.reply(1, Reply{HTTPStatus: 200, InstanceUUID: "i-1"})
		ready.set(1, true)
		c.Recover(ctx)
		synctest.Wait()
		if send.count() != 2 {
			t.Fatalf("in-flight recovery probe count = %d, want 2", send.count())
		}

		src.mu.Lock()
		src.targets = []Target{{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute}}
		src.mu.Unlock()
		c.Start(ctx)
		synctest.Wait()
		stopped := c.Health(1)
		if stopped.Status != StatusNoReplica || len(stopped.Recent) != 1 || !stopped.AwaitingReplica {
			t.Errorf("health when stopped = %+v, want no-replica awaiting recovery with prior history", stopped)
		}
		if hasLifecycleProbe(c, 1) {
			t.Error("recovery probe remained in flight after stop canceled it")
		}

		releaseGate()
		c.Wait()
		setLifecycleGate(send, 1, nil)
		c.Recover(ctx)
		synctest.Wait()
		c.Wait()
		if send.count() != 3 {
			t.Errorf("probe count after recovery = %d, want a new recovery probe", send.count())
		}
		if h := c.Health(1); h.Status != StatusOK || len(h.Recent) != 2 {
			t.Errorf("health after recovery = %+v, want recovered OK with preserved history", h)
		}
	})
}

func TestInvalidatingQueuedProbeCancelsItBeforeSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		targets := []Target{
			{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute, Active: true},
			{DeploymentID: 2, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute, Active: true},
		}
		c, src, send := lifecycleChecker(nil, targets, map[uint]Reply{1: {HTTPStatus: 200}, 2: {HTTPStatus: 200}})
		c.concurrency = 1
		gates := map[uint]chan struct{}{1: make(chan struct{}), 2: make(chan struct{})}
		var release1, release2 sync.Once
		releaseGate := func(id uint) {
			if id == 1 {
				release1.Do(func() { close(gates[1]) })
			} else {
				release2.Do(func() { close(gates[2]) })
			}
		}
		defer func() {
			releaseGate(1)
			releaseGate(2)
			c.Wait()
		}()
		setLifecycleGate(send, 1, gates[1])
		setLifecycleGate(send, 2, gates[2])

		c.Start(ctx)
		synctest.Wait()
		ids := sentLifecycleIDs(send)
		if len(ids) != 1 {
			t.Fatalf("probes entered sender = %v, want exactly one with one slot", ids)
		}
		inSender := ids[0]
		queued := uint(1)
		if inSender == queued {
			queued = 2
		}
		if !hasLifecycleProbe(c, queued) {
			t.Fatalf("queued deployment %d lacks in-flight deduplication marker", queued)
		}

		src.mu.Lock()
		src.targets = []Target{targets[inSender-1]}
		src.mu.Unlock()
		c.Start(ctx)
		synctest.Wait()
		if len(sentLifecycleIDs(send)) != 1 {
			t.Errorf("queued invalidated probe entered sender: %v", sentLifecycleIDs(send))
		}
		if hasLifecycleProbe(c, queued) {
			t.Errorf("queued invalidated probe %d did not release its marker", queued)
		}

		releaseGate(inSender)
		releaseGate(queued)
		c.Wait()
	})
}
