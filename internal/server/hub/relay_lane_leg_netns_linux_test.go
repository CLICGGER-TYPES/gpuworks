//go:build linux

package hub

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

// The leader's check of a forwarded current lane judges the leg between the
// leader and the forwarding member F, on real TCP connections inside a private
// network namespace, where the test cuts a leg by dropping its packets
// (iptables DROP: no RST, nothing delivered, as on a black-holed route). The
// leader's end of the lane has the member route's keepalive (1 s idle, 1 s
// interval, ADR 0110 decision 10.5), as in production.
//
// Three legs make the lane: the leader ↔ F (the port the test cuts), F's
// relay, which copies bytes between its two connections at the agent's rate,
// and F ↔ the agent, whose reader the test can stall (a congested or stalled
// agent link). The agent answers yamux pings only while its reader runs, so
// a stalled agent never answers a pong.
//
// The tests need CAP_NET_ADMIN in a fresh namespace: they re-run this binary
// under `sudo -n unshare -n`, and skip where that is not possible (failing
// under GPUWORKS_TEST_STRICT=1). CI runs them as root.

const legNetnsEnv = "GPUWORKS_HUB_LEG_NETNS"

// inLegNetns runs the calling test in a private network namespace as root,
// and reports true in that child; in the parent it waits for the child and
// reports false.
func inLegNetns(t *testing.T) bool {
	t.Helper()
	if os.Getenv(legNetnsEnv) == t.Name() {
		for _, args := range [][]string{{"ip", "link", "set", "lo", "up"}} {
			if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v: %s", args, err, out)
			}
		}
		return true
	}
	why := ""
	switch {
	case os.Geteuid() == 0:
		// Root already: a namespace of its own keeps the host's rules apart.
	case exec.Command("sudo", "-n", "true").Run() != nil:
		why = "no root and no passwordless sudo to make a network namespace"
	}
	for _, tool := range []string{"unshare", "ip", "iptables"} {
		if _, err := exec.LookPath(tool); err != nil {
			why = tool + " not found"
		}
	}
	if why == "" {
		// Root in a container without CAP_SYS_ADMIN cannot make one.
		probe := []string{"unshare", "-n", "true"}
		if os.Geteuid() != 0 {
			probe = append([]string{"sudo", "-n"}, probe...)
		}
		if out, err := exec.Command(probe[0], probe[1:]...).CombinedOutput(); err != nil {
			why = fmt.Sprintf("cannot make a network namespace: %v: %s", err, out)
		}
	}
	if why != "" {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal(why)
		}
		t.Skip(why)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"unshare", "-n", "env", legNetnsEnv + "=" + t.Name(), bin, "-test.run", "^" + t.Name() + "$", "-test.count=1", "-test.v"}
	if os.Geteuid() != 0 {
		args = append([]string{"sudo", "-n"}, args...)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("the test in its network namespace failed: %v", err)
	}
	return false
}

// iptablesDrop drops the packets of the TCP port in both directions until
// the returned function restores them.
func iptablesDrop(t *testing.T, port int) func() {
	t.Helper()
	rules := [][]string{
		{"INPUT", "-p", "tcp", "--dport", fmt.Sprint(port), "-j", "DROP"},
		{"INPUT", "-p", "tcp", "--sport", fmt.Sprint(port), "-j", "DROP"},
	}
	for _, r := range rules {
		if out, err := exec.Command("iptables", append([]string{"-A"}, r...)...).CombinedOutput(); err != nil {
			t.Fatalf("iptables -A %v: %v: %s", r, err, out)
		}
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		for _, r := range rules {
			_ = exec.Command("iptables", append([]string{"-D"}, r...)...).Run()
		}
	}
	t.Cleanup(restore)
	return restore
}

// The bound on a cut leg (ADR 0110 decision 10.6): the last sample that
// sees the acknowledgement fresh is at most legAckFresh after the cut, and
// the verdict a timeout after it; where it was already stale, a ping
// interval plus a timeout. legCutMargin covers the timers and the kernel's
// millisecond readings, not another sample.
func legCutBound() time.Duration {
	return max(legAckFresh, time.Duration(livenessPingInterval.Load())) + time.Duration(livenessPingTimeout.Load()) + legCutMargin
}

const legCutMargin = 300 * time.Millisecond

// An agent whose link stalls (its reader stops, as behind a congested or dead
// last mile) answers no pong, but the leg to F is healthy. An idle lane keeps
// its keepalive answered; it is not judged dead for many timeouts, then the
// leg to F is cut and the lane is closed within the bound, the session going
// on. A lane whose push F's relay can no longer pass on sees F's window shut
// with its zero-window probes answered, and one whose agent reads slowly
// sees its push acknowledged a little at a time: neither is judged dead. (A
// cut behind a window already shut shows only at the kernel's next
// zero-window probe, which backs off; that case is F's own verdict, ADR 0106
// decision 6, and is not timed here.) With the pong as the only signal (the
// rule before this check judged the leg) each of these lanes is closed after
// a timeout.
//
//	go test ./internal/server/hub -count=1 -run '^TestARelayedLaneOnAStalledAgentLinkIsJudgedByItsLegToTheForwardingMember$' -v
func TestARelayedLaneOnAStalledAgentLinkIsJudgedByItsLegToTheForwardingMember(t *testing.T) {
	if !inLegNetns(t) {
		return
	}
	hold := 4 * time.Duration(livenessPingTimeout.Load())
	// watch samples the leg while the lane is held and reports whether it
	// was ever seen with F's window shut and its probe answered.
	watch := func(l *legLane, d time.Duration) (shut, windowKnown bool) {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			if r, ok := l.activity.leg(); ok {
				windowKnown = windowKnown || r.windowKnown
				shut = shut || r.shutAndAnswered
			}
		}
		return shut, windowKnown
	}

	// An idle lane on a stalled agent link, then a cut. With production's
	// keepalive the kernel aborts the leader's end about 4 s after the last
	// acknowledgement, which races the check's 3.5-4.5 s (ADR 0110 decision
	// 10.6): either may close it, so only the bound is required. With a
	// keepalive that cannot abort within the window, the check must close it
	// itself and send the notice.
	for _, tc := range []struct {
		name    string
		count   int
		byCheck bool
	}{
		{"idle lane, production keepalive", productionKeepAliveCount, false},
		{"idle lane, closed by the check", 30, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLegLaneKeepAlive(t, nil, tc.count, true)
			l.settle(t)
			l.attach()
			start := l.activity.read.Load()
			time.Sleep(hold)
			if l.lane.IsClosed() {
				t.Fatal("an idle lane whose agent link stalled was closed while its leg to the forwarding member answered")
			}
			if read := l.activity.read.Load(); read != start {
				t.Fatalf("the stalled agent sent %d bytes; the test means the pong to stay unanswered", read-start)
			}
			cut := time.Now()
			iptablesDrop(t, l.fPort)
			waitFor(t, legCutBound()+time.Second, l.lane.IsClosed, "the lane whose leg to the forwarding member was cut to close")
			took := time.Since(cut)
			t.Logf("closed %s after the cut", took)
			if took > legCutBound() {
				t.Fatalf("closed %s after the cut, want within %s", took, legCutBound())
			}
			if tc.byCheck {
				// The check sends the notice after it closes the lane and
				// writes its log line, on the same goroutine
				// (watchRelayedLane): wait for it.
				waitFor(t, time.Second, func() bool { return l.notices.Load() >= 1 }, "the data.lane_lost notice after the check closed the lane")
				// One attach runs one check, which sends once, and only
				// after it took the lane off (detachDataIfCurrent): a second
				// notice could only be there already.
				if n := l.notices.Load(); n != 1 {
					t.Fatalf("%d data.lane_lost notices, want one", n)
				}
				t.Logf("one data.lane_lost notice")
			}
			if got := l.s.endedFor(); got != "" {
				t.Fatalf("the session ended as %q; only its lane is dead", got)
			}
		})
	}

	t.Run("lane with a push the agent does not read", func(t *testing.T) {
		l := newStalledLegLane(t, nil)
		l.settle(t)
		l.push()
		time.Sleep(time.Second) // the buffers on the way fill
		l.attach()
		start := l.activity.read.Load()
		shut, windowKnown := watch(l, hold)
		if l.lane.IsClosed() {
			t.Fatal("a lane whose push the stalled agent does not take was closed while the forwarding member answered its window probes")
		}
		if read := l.activity.read.Load(); read != start {
			t.Fatalf("the stalled agent sent %d bytes; the test means the pong to stay unanswered", read-start)
		}
		if !windowKnown {
			t.Skip("this kernel does not report the peer's window (before Linux 6.2); such a lane is closed after a timeout, as the rule states")
		}
		if !shut {
			t.Fatal("the forwarding member's window never shut: the fixture does not hold the push on the leader's leg")
		}
	})

	t.Run("lane with a push the agent reads slowly", func(t *testing.T) {
		l := newLegLane(t, nil)
		l.slow.Store(true)
		l.push()
		l.attach()
		before := l.got.Load()
		watch(l, hold)
		if l.lane.IsClosed() {
			t.Fatal("a lane whose agent takes its push slowly was closed while the forwarding member acknowledged it")
		}
		if l.got.Load() == before {
			t.Fatal("the slow agent read nothing")
		}
		t.Logf("the agent read %d bytes in %s", l.got.Load()-before, hold)
	})

	// The control: the same three lanes judged by the pong and bytes read
	// only, as before the leg was read, are each closed after a timeout.
	for _, tc := range []struct {
		name  string
		setup func(*legLane)
	}{
		{"idle lane", func(l *legLane) { l.stalled.Store(true); time.Sleep(time.Second) }},
		{"push the agent does not read", func(l *legLane) { l.stalled.Store(true); l.push(); time.Sleep(time.Second) }},
		{"push the agent reads slowly", func(l *legLane) { l.slow.Store(true); l.push() }},
	} {
		t.Run("without the leg/"+tc.name, func(t *testing.T) {
			l := newLegLane(t, nil)
			l.activity.leg = nil
			tc.setup(l)
			l.attach()
			waitFor(t, hold, l.lane.IsClosed, "the lane judged by its pong alone to close")
		})
	}
}

// Each signal on its own keeps the lane: a pong (the agent answers), bytes
// read (a transfer up whose pong waits behind it: here the agent's reader
// stalls while it keeps writing), and the leg's keepalive answered (the
// agent stalled, idle). Cutting the leg while the agent keeps answering
// nothing closes it within the bound.
//
//	go test ./internal/server/hub -count=1 -run '^TestEachLegSignalKeepsARelayedLaneAlone$' -v
func TestEachLegSignalKeepsARelayedLaneAlone(t *testing.T) {
	if !inLegNetns(t) {
		return
	}
	hold := 3 * time.Duration(livenessPingTimeout.Load())
	t.Run("pong", func(t *testing.T) {
		l := newLegLane(t, nil)
		l.activity.leg = func() (legReading, bool) { return legReading{}, false } // only the pong counts
		l.attach()
		time.Sleep(hold)
		if l.lane.IsClosed() {
			t.Fatal("a lane whose agent answers was closed")
		}
	})
	t.Run("bytes read", func(t *testing.T) {
		l := newStalledLegLane(t, nil)                                            // no pong
		l.activity.leg = func() (legReading, bool) { return legReading{}, false } // only the bytes count
		l.attach()
		// The agent's side keeps sending a trickle on streams of its own:
		// the bytes arrive at the leader while its pongs cannot (the agent
		// does not read the pings).
		stop := make(chan struct{})
		defer close(stop)
		before := l.activity.read.Load()
		go func() {
			chunk := make([]byte, 256)
			for {
				stream, err := l.agent.OpenStream(context.Background())
				if err != nil {
					return
				}
				for {
					select {
					case <-stop:
						return
					case <-time.After(250 * time.Millisecond):
					}
					if _, err := stream.Write(chunk); err != nil {
						break
					}
				}
			}
		}()
		time.Sleep(hold)
		if l.lane.IsClosed() {
			t.Fatal("a lane still delivering bytes was closed for its late pong")
		}
		if l.activity.read.Load() == before {
			t.Fatal("nothing arrived from the agent's side")
		}
	})
	t.Run("keepalive answered", func(t *testing.T) {
		// Stalled from the start, the agent sends nothing during the hold
		// (not even its own keepalive), so only the leg can keep the lane.
		l := newStalledLegLane(t, nil)
		l.settle(t)
		l.attach()
		time.Sleep(hold)
		if l.lane.IsClosed() {
			t.Fatal("an idle lane whose leg answers keepalive was closed while its agent stalled")
		}
	})
}

// A busy lane cut while a ping is outstanding: bytes from the agent's side
// arrived after the ping was sent (an upload whose pong waits behind it),
// then the leg to the forwarding member was cut. That progress must not buy
// the lane a whole second timeout counted from the ping's deadline: the check
// samples the lane every livenessSampleInterval, the first sample after the
// cut sees the bytes, and the verdict comes a timeout after it, at most a
// sample plus a timeout after the cut (ADR 0110 decision 10.6). Comparing
// only at the deadline, it comes two timeouts after the ping. The legs and
// their TCP_INFO are real; the check's timers are the test's, so the cut
// falls inside the ping, and the time to the verdict is what the fired timers
// stand for, from the ping.
//
//	go test ./internal/server/hub -count=1 -run '^TestABusyLaneCutDuringAPingIsJudgedATimeoutAfterTheCut$' -v
func TestABusyLaneCutDuringAPingIsJudgedATimeoutAfterTheCut(t *testing.T) {
	if !inLegNetns(t) {
		return
	}
	clock := newLivenessClock()
	l := newStalledLegLane(t, clock) // the agent reads nothing, so no pong
	l.attach()
	ofLane := func(wait livenessWait) func(*livenessTick) bool {
		return func(k *livenessTick) bool {
			return k.s == l.s && k.checked == l.lane && k.check == checkCurrentLane && k.wait == wait
		}
	}
	clock.await(t, ofLane(livenessWaitPing), "the first ping").fire()
	pending := clock.await(t, ofLane(livenessWaitAnswer), "the outstanding ping's first timer")
	atPing := l.activity.read.Load()

	// The agent's side sends after the ping.
	stream, err := l.agent.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const sent = 512
	if _, err := stream.Write(make([]byte, sent)); err != nil {
		t.Fatal(err)
	}
	// All of it, the frame header and the body: bytes still arriving at a
	// later sample would be progress of their own, after the cut.
	waitFor(t, 5*time.Second, func() bool { return l.activity.read.Load() >= atPing+sent+12 }, "the bytes sent after the ping to arrive")
	for last := uint64(0); last != l.activity.read.Load(); time.Sleep(200 * time.Millisecond) {
		last = l.activity.read.Load() // until nothing more arrives (the stream's opening frame)
	}
	// The cut, and the leg's last acknowledgement goes stale.
	iptablesDrop(t, l.fPort)
	waitFor(t, 2*legAckFresh+time.Second, func() bool { return !l.activity.load().leg }, "the leg to stop answering after the cut")

	// A sample is no longer than the wait between pings, so the bound is the
	// one a cut between pings has: interval plus timeout.
	limit := time.Duration(livenessPingInterval.Load() + livenessPingTimeout.Load())
	var after time.Duration
	for pending != nil {
		after += pending.d
		if after > limit {
			t.Fatalf("the lane is still open %s (timer time) after the ping, want closed within %s (a ping interval plus a timeout)", after, limit)
		}
		fired := pending
		fired.fire()
		pending = nextTimerOrClose(t, clock, func(k *livenessTick) bool { return ofLane(livenessWaitAnswer)(k) && k != fired }, l.lane.IsClosed)
	}
	if after < limit {
		t.Fatalf("the lane closed %s (timer time) after the ping: the bytes after it should have restarted the timeout at the first sample", after)
	}
	t.Logf("closed %s (timer time) after the ping", after)
	if got := l.s.endedFor(); got != "" {
		t.Fatalf("the session ended as %q; only its lane is dead", got)
	}
}

// nextTimerOrClose returns the next pending timer match accepts, or nil once
// closed reports true.
func nextTimerOrClose(t *testing.T, clock *livenessClock, match func(*livenessTick) bool, closed func() bool) *livenessTick {
	t.Helper()
	deadline := time.Now().Add(sessionEndWait)
	for time.Now().Before(deadline) {
		clock.mu.Lock()
		for _, p := range clock.pending {
			if match(p) {
				clock.mu.Unlock()
				return p
			}
		}
		clock.mu.Unlock()
		if closed() {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("neither another timer nor the lane closed")
	return nil
}
