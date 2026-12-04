package healthcheck

import (
	"context"
	"sync"
	"testing"
	"time"
)

type lifecycleSender struct {
	mu       sync.Mutex
	calls    int
	entered  chan uint
	release2 chan struct{}
	release  sync.Once
}

func (s *lifecycleSender) Probe(ctx context.Context, id uint, _ string, _ map[string]any) Reply {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	s.entered <- id
	if call == 2 {
		select {
		case <-s.release2:
		case <-ctx.Done():
			return Reply{Message: ctx.Err().Error()}
		}
	}
	return Reply{HTTPStatus: 200, InstanceUUID: "i-1"}
}

func (s *lifecycleSender) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *lifecycleSender) releaseSecondProbe() { s.release.Do(func() { close(s.release2) }) }

func waitLifecycleProbe(t *testing.T, entered <-chan uint) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for health probe")
	}
}

func newLifecycleChecker(ready Readiness) (*Checker, *fakeSource, *lifecycleSender) {
	clock := &fakeClock{t: time.UnixMilli(1_000_000)}
	sender := &lifecycleSender{entered: make(chan uint, 8), release2: make(chan struct{})}
	source := &fakeSource{targets: []Target{{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute, Active: true}}}
	checker := New(source, sender, ready)
	checker.now = clock.now
	return checker, source, sender
}

func TestOldProbeCannotOverwriteReenabledDeployment(t *testing.T) {
	c, src, send := newLifecycleChecker(nil)
	t.Cleanup(func() { send.releaseSecondProbe(); c.Wait() })
	ctx := context.Background()

	c.Start(ctx)
	waitLifecycleProbe(t, send.entered)
	c.Wait()
	if h := c.Health(1); h.Status != StatusOK || len(h.Recent) != 1 {
		t.Fatalf("initial health = %+v, want one successful probe", h)
	}

	c.Start(ctx)
	waitLifecycleProbe(t, send.entered) // second probe remains blocked
	src.mu.Lock()
	src.targets = nil
	src.mu.Unlock()
	c.Start(ctx) // disabling removes the old record
	src.mu.Lock()
	src.targets = []Target{{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute, Active: true}}
	src.mu.Unlock()
	c.Start(ctx) // re-enabling starts with pending health while old probe is in flight
	whileBlocked := c.Health(1)
	callsWhileBlocked := send.callCount()

	send.releaseSecondProbe()
	c.Wait()
	afterOldProbe := c.Health(1)

	if whileBlocked.Status != StatusPending {
		t.Errorf("re-enabled health while old probe was blocked = %v, want pending", whileBlocked.Status)
	}
	if callsWhileBlocked != 2 {
		t.Errorf("probes while old probe was in flight = %d, want 2 total", callsWhileBlocked)
	}
	if afterOldProbe.Status != StatusPending || len(afterOldProbe.Recent) != 0 {
		t.Errorf("old probe overwrote re-enabled record: %+v, want pending with no history", afterOldProbe)
	}

	c.Start(ctx)
	waitLifecycleProbe(t, send.entered)
	c.Wait()
	if h := c.Health(1); h.Status != StatusOK || len(h.Recent) != 1 {
		t.Errorf("health after next probe = %+v, want one successful probe", h)
	}
}

func TestOldProbeCannotOverwriteStoppedHealthAndRecoveryStillWorks(t *testing.T) {
	ready := &fakeReadiness{ready: map[uint]bool{}}
	c, src, send := newLifecycleChecker(ready)
	t.Cleanup(func() { send.releaseSecondProbe(); c.Wait() })
	ctx := context.Background()

	c.Start(ctx)
	waitLifecycleProbe(t, send.entered)
	c.Wait()
	if h := c.Health(1); h.Status != StatusOK || len(h.Recent) != 1 {
		t.Fatalf("initial health = %+v, want one successful probe", h)
	}

	c.Start(ctx)
	waitLifecycleProbe(t, send.entered) // second probe remains blocked
	src.mu.Lock()
	src.targets = []Target{{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 10 * time.Minute}}
	src.mu.Unlock()
	c.Start(ctx)
	stopped := c.Health(1)

	send.releaseSecondProbe()
	c.Wait()
	afterOldProbe := c.Health(1)
	if stopped.Status != StatusNoReplica || len(stopped.Recent) != 1 {
		t.Errorf("health on stop = %+v, want no-replica with prior history", stopped)
	}
	if afterOldProbe.Status != StatusNoReplica || len(afterOldProbe.Recent) != 1 {
		t.Errorf("old probe overwrote stopped health/history: %+v", afterOldProbe)
	}

	ready.set(1, true)
	c.Recover(ctx)
	c.Wait()
	if send.callCount() != 3 {
		t.Errorf("recovery probe count = %d, want 3", send.callCount())
	}
	if h := c.Health(1); h.Status != StatusOK || len(h.Recent) != 2 {
		t.Errorf("health after replica recovery = %+v, want recovered OK with preserved history", h)
	}
}
