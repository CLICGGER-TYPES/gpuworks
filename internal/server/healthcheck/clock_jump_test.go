package healthcheck

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// splitClockSender separates the monotonic elapsed duration of each probe from
// the host wall clock so tests can simulate wall-clock jumps (+300s / -300s)
// between and during checks (GWKS-953).
type splitClockSender struct {
	mu      sync.Mutex
	wall    *fakeClock
	mono    *fakeClock
	reply   Reply
	took    time.Duration
	onProbe func(ctx context.Context)
}

func (s *splitClockSender) Probe(ctx context.Context, _ uint, _ string, _ map[string]any) Reply {
	s.mu.Lock()
	onProbe := s.onProbe
	took := s.took
	reply := s.reply
	s.mu.Unlock()
	if onProbe != nil {
		onProbe(ctx)
	}
	s.mono.advance(took)
	s.wall.advance(took)
	return reply
}

func (s *splitClockSender) setReply(r Reply) {
	s.mu.Lock()
	s.reply = r
	s.mu.Unlock()
}

// GWKS-953: after the leader wall clock jumps +300s forward and then jumps
// -300s back, chat-mode health checks must keep producing new results on every
// round, keep accurate monotonic latency even across mid-probe wall jumps,
// stamp strictly increasing sequence numbers and member attribution, and report
// fault -> clear recovery immediately on the next round rather than being
// shadowed by the older future-stamped probe.
func TestClockJumpForwardAndBackContinuesProbesWithMonotonicSeq(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	wall := &fakeClock{t: base}
	mono := &fakeClock{t: base}

	send := &splitClockSender{
		wall:  wall,
		mono:  mono,
		reply: Reply{HTTPStatus: 200, InstanceUUID: "i-1"},
		took:  50 * time.Millisecond,
	}
	src := &fakeSource{targets: []Target{
		{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: time.Minute, Active: true},
	}}
	c := New(src, send, nil).WithMemberID(func() uint64 { return 42 })
	c.now = wall.now
	c.monoNow = mono.now
	c.concurrency = 1

	// Round 1: normal baseline before jump.
	round(c)
	p1, ok := c.Health(1).Last()
	if !ok || p1.Status != StatusOK || p1.Seq != 1 || p1.MemberID != 42 || p1.LatencyMS != 50 {
		t.Fatalf("baseline probe = %+v (ok=%v)", p1, ok)
	}

	// Leader wall clock jumps +300s forward; monotonic advances by one 60s round.
	wall.advance(300*time.Second + time.Minute)
	mono.advance(time.Minute)
	round(c)
	p2, ok := c.Health(1).Last()
	if !ok || p2.Status != StatusOK || p2.Seq != 2 || p2.MemberID != 42 || p2.LatencyMS != 50 {
		t.Fatalf("jumped-forward probe = %+v (ok=%v)", p2, ok)
	}

	// Leader wall clock jumps -300s back; monotonic advances by 60s.
	// Simulate fault injection after jump-back, then clear.
	wall.advance(-300*time.Second + time.Minute)
	mono.advance(time.Minute)
	send.setReply(Reply{HTTPStatus: 500, InstanceUUID: "i-1", Message: "injected fault"})
	round(c)
	p3, ok := c.Health(1).Last()
	if !ok || p3.Status != StatusFailed || p3.Seq != 3 || p3.MemberID != 42 {
		t.Fatalf("fault probe after jump-back = %+v (ok=%v)", p3, ok)
	}
	if p3.AtMS >= p2.AtMS {
		t.Fatalf("expected p3.AtMS (%d) < p2.AtMS (%d) after -300s jump-back", p3.AtMS, p2.AtMS)
	}

	// Clear fault and run the next round 60s later: Last() must return the new
	// ok probe even though its wall-clock AtMS is still earlier than p2.AtMS.
	wall.advance(time.Minute)
	mono.advance(time.Minute)
	send.setReply(Reply{HTTPStatus: 200, InstanceUUID: "i-1"})
	round(c)
	h := c.Health(1)
	p4, ok := h.Last()
	if !ok || h.Status != StatusOK || p4.Status != StatusOK || p4.Seq != 4 || p4.MemberID != 42 || p4.LatencyMS != 50 {
		t.Fatalf("recovered probe after clear = %+v (status=%s, ok=%v)", p4, h.Status, ok)
	}
	if p4.AtMS >= p2.AtMS {
		t.Fatalf("expected p4.AtMS (%d) < p2.AtMS (%d) while wall clock is still behind future jump", p4.AtMS, p2.AtMS)
	}
	if len(h.Recent) != 4 {
		t.Fatalf("recent len = %d, want 4", len(h.Recent))
	}
	for i := 1; i < len(h.Recent); i++ {
		if h.Recent[i].Seq <= h.Recent[i-1].Seq {
			t.Fatalf("recent seq not strictly increasing at %d: %+v", i, h.Recent)
		}
	}

	// Mid-probe wall-clock jump forward (+300s) must not cause a false timeout,
	// and mid-probe wall-clock jump backward (-300s) must not produce negative latency.
	send.mu.Lock()
	send.onProbe = func(context.Context) { wall.advance(300 * time.Second) }
	send.mu.Unlock()
	round(c)
	p5, _ := c.Health(1).Last()
	if p5.Status != StatusOK || p5.LatencyMS != 50 || p5.Seq != 5 {
		t.Fatalf("mid-probe +300s jump probe = %+v, want ok with 50ms latency and seq 5", p5)
	}

	send.mu.Lock()
	send.onProbe = func(context.Context) { wall.advance(-300 * time.Second) }
	send.mu.Unlock()
	round(c)
	p6, _ := c.Health(1).Last()
	if p6.Status != StatusOK || p6.LatencyMS != 50 || p6.Seq != 6 {
		t.Fatalf("mid-probe -300s jump probe = %+v, want ok with 50ms latency and seq 6", p6)
	}
}

// wedgedSender ignores ctx cancellation on its first call (blocking on release)
// and answers normally on subsequent calls.
type wedgedSender struct {
	calls   atomic.Int32
	release chan struct{}
}

func (w *wedgedSender) Probe(_ context.Context, _ uint, _ string, _ map[string]any) Reply {
	if w.calls.Add(1) == 1 {
		<-w.release
		return Reply{HTTPStatus: 200, InstanceUUID: "late"}
	}
	return Reply{HTTPStatus: 200, InstanceUUID: "i-1"}
}

// GWKS-953: a probe that stalls past its monotonic threshold without honoring
// ctx cancellation must still time out, release inflight, and allow subsequent
// rounds to check the deployment instead of skipping it forever.
func TestWedgedProbeTimesOutMonotonicallyAndReleasesNextRound(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	send := &wedgedSender{release: release}
	src := &fakeSource{targets: []Target{
		{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: 30 * time.Millisecond, Active: true},
	}}
	c := New(src, send, nil)
	c.timeoutGrace = 10 * time.Millisecond
	c.concurrency = 1

	// Round 1 wedges inside send.Probe; check must time out and release inflight.
	done := make(chan struct{})
	go func() {
		round(c)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wedged probe blocked round completion past monotonic threshold")
	}
	p1, ok := c.Health(1).Last()
	if !ok || p1.Status != StatusTimeout || p1.LatencyMS != 30 || p1.Seq != 1 {
		t.Fatalf("after wedged round: %+v (ok=%v)", p1, ok)
	}

	// Round 2 must NOT be skipped; it probes and records ok with Seq 2.
	round(c)
	p2, ok := c.Health(1).Last()
	if !ok || p2.Status != StatusOK || p2.InstanceUUID != "i-1" || p2.Seq != 2 {
		t.Fatalf("after recovery round: %+v (ok=%v)", p2, ok)
	}
	if got := send.calls.Load(); got != 2 {
		t.Fatalf("sender calls = %d, want 2", got)
	}
}

// GWKS-953: Checker.Run's monotonic ticker continues firing rounds after the
// wall clock jumps +300s and back -300s, detecting a fault and recovering to ok
// with strictly increasing Seq after clear.
func TestRunContinuesCheckingAcrossWallClockJumpAndFaultClear(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	wall := &fakeClock{t: base}
	send := &splitClockSender{
		wall:  wall,
		mono:  &fakeClock{t: base},
		reply: Reply{HTTPStatus: 200, InstanceUUID: "i-1"},
		took:  2 * time.Millisecond,
	}
	src := &fakeSource{targets: []Target{
		{DeploymentID: 1, Kind: KindChat, Path: "/v1/chat/completions", Threshold: time.Second, Active: true},
	}}
	c := New(src, send, nil).WithMemberID(func() uint64 { return 9 })
	c.now = wall.now
	c.monoNow = time.Now
	c.interval = 15 * time.Millisecond
	c.recoverEvery = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	waitFor := func(desc string, cond func(Probe, bool) bool) Probe {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			p, ok := c.Health(1).Last()
			if cond(p, ok) {
				return p
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s (last=%+v ok=%v)", desc, p, ok)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// Jump wall clock +300s forward and observe an ok check at the jumped time.
	wall.advance(300 * time.Second)
	jumped := waitFor("ok check during +300s jump", func(p Probe, ok bool) bool {
		return ok && p.Status == StatusOK && p.AtMS >= base.Add(300*time.Second).UnixMilli()
	})

	// Jump wall clock -300s back and inject a fault.
	wall.advance(-300 * time.Second)
	send.setReply(Reply{HTTPStatus: 503, InstanceUUID: "i-1", Message: "fault"})
	failed := waitFor("fault check after -300s jump-back", func(p Probe, ok bool) bool {
		return ok && p.Seq > jumped.Seq && p.Status == StatusFailed
	})
	if failed.AtMS >= jumped.AtMS {
		t.Fatalf("expected failed.AtMS (%d) < jumped.AtMS (%d)", failed.AtMS, jumped.AtMS)
	}

	// Clear fault and verify recovery produces a newer ok probe with higher Seq.
	send.setReply(Reply{HTTPStatus: 200, InstanceUUID: "i-1"})
	recovered := waitFor("ok check after clear", func(p Probe, ok bool) bool {
		return ok && p.Seq > failed.Seq && p.Status == StatusOK
	})
	if recovered.MemberID != 9 || recovered.AtMS >= jumped.AtMS {
		t.Fatalf("recovered probe = %+v, want member_id=9 and AtMS < jumped (%d)", recovered, jumped.AtMS)
	}
}
