package hub

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The member-route cut of GWKS-770: the entry hands the agent's control
// connection to G and its data lane to F, and F's route to the leader is cut.
// The session's own connection still carries and its pings are answered, so
// nothing ends it; the data lane, forwarded byte for byte through F, carries
// every inference stream to the node and does not. The leader pings the
// current lane itself, closes it once a ping goes unanswered, and tells the
// agent over the control connection, which dials a new lane at once: the
// tunnel in flight fails with the retryable data-lane error instead of
// hanging until F's own verdict, and a tunnel opened afterwards gets the new
// lane. The session is never ended, and nothing waits on F, whose relay and
// forwarding stay as they are (the black hole delivers no close).
//
//	go test ./internal/server/hub -count=1 -run '^TestLeaderClosesARelayedDataLaneWhoseMemberRouteStopsCarrying$'
func TestLeaderClosesARelayedDataLaneWhoseMemberRouteStopsCarrying(t *testing.T) {
	c := newRouteCut(t)
	c.via.Store(c.g)
	c.dataVia.Store(c.f)
	c.startAgent()
	sess, lane := c.session(nil)
	laneTick := func(wait livenessWait, d int64) func(*livenessTick) bool {
		return func(k *livenessTick) bool {
			// Only the current lane's check pings it: the lane never retires
			// here.
			return k.s == sess && k.checked == lane && k.check == checkCurrentLane && k.wait == wait && k.d == time.Duration(d)
		}
	}

	// Healthy: the lane answers, and the check only waits for the next
	// round. Without the leader's check of the current lane no timer is
	// asked for, and the await names the missing check.
	first := c.clock.await(t, laneTick(livenessWaitPing, livenessPingInterval.Load()), "the leader's liveness check of the relayed current data lane")
	first.fire()
	c.clock.await(t, func(k *livenessTick) bool {
		return laneTick(livenessWaitPing, livenessPingInterval.Load())(k) && k != first
	}, "the round after an answered ping")
	if lane.IsClosed() {
		t.Fatal("a relayed data lane whose pings are answered was closed")
	}

	engine := newChainEngine(t)
	inFlight := c.request(engine)

	c.f.hole.setCut(true)
	interval := c.clock.await(t, laneTick(livenessWaitPing, livenessPingInterval.Load()), "the next ping after the cut")
	// The agent's next lane reaches the leader through G: the entry hands
	// it to a member that carries (here G; in the field, another pick of
	// the entry or the same member after its own verdict).
	fired := fireUnansweredLaneSamples(t, c.clock, sess, lane, checkCurrentLane, interval, func() {
		c.dataVia.Store(c.g)
	})

	if err := tunnelError(t, inFlight); !errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("the tunnel in flight failed with %v, want ErrDataLaneUnavailable", err)
	}
	if took := time.Since(fired); took >= 4*time.Second {
		t.Fatalf("the tunnel in flight failed %s after the verdict", took)
	}
	if !lane.IsClosed() {
		t.Fatal("the dead relayed data lane is still open")
	}
	if got := sess.endedFor(); got != "" {
		t.Fatalf("the session whose own connection carries ended as %q", got)
	}
	// The lane is closed before the line is written.
	deadLine := "relayed data lane stopped answering on the member route; closed it and asked the agent for a new one"
	waitFor(t, sessionEndWait, func() bool { return len(c.log.lines(deadLine)) >= 1 }, "the line for the dead lane")
	if lines := c.log.lines(deadLine); len(lines) != 1 {
		t.Fatalf("want one line for the dead lane, got %q", lines)
	}

	// A request after the verdict gets the agent's next lane on the same
	// session, within the reattach wait (ADR 0024): the agent dialed it on
	// the notice, not on a close that the cut path never delivers.
	type opened struct {
		conn net.Conn
		err  error
	}
	next := make(chan opened, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sessionEndWait)
		defer cancel()
		conn, err := c.h.OpenTunnel(ctx, c.uuid, engine.addr)
		next <- opened{conn, err}
	}()
	got := <-next
	if got.err != nil {
		t.Fatalf("the request after the verdict failed: %v", got.err)
	}
	if took := time.Since(fired); took >= dataLaneReattachWait {
		t.Fatalf("the agent's next lane came %s after the verdict, beyond the reattach wait", took)
	}
	if s := c.h.session(c.uuid); s != sess {
		t.Fatal("the request after the verdict rode another session")
	}
	if _, err := io.WriteString(got.conn, "request\n"); err != nil {
		t.Fatal(err)
	}
	request := &chainRequest{conn: got.conn, in: bufio.NewReader(got.conn)}
	_ = got.conn.SetReadDeadline(time.Now().Add(sessionEndWait))
	if line, err := request.in.ReadString('\n'); err != nil || line != "part1\n" {
		t.Fatalf("the request after the verdict read %q, %v", line, err)
	}
	close(engine.release)
	request.finish(t, "the request on the agent's next lane")
	sess.dataMu.Lock()
	fresh := sess.data
	sess.dataMu.Unlock()
	if fresh == nil || fresh == lane {
		t.Fatal("the session has no new data lane")
	}
	if got := sess.endedFor(); got != "" {
		t.Fatalf("the session ended as %q", got)
	}
	if lines := c.log.lines("relayed agent session stopped answering on the member route; ending it"); len(lines) != 0 {
		t.Fatalf("the session whose own connection carries was judged lost: %q", lines)
	}
}

func (s *Session) laneBytesRead(lane *yamux.Session) uint64 {
	s.dataMu.Lock()
	rec := s.lanes[lane]
	var activity *laneActivity
	if rec != nil {
		activity = rec.activity
	}
	s.dataMu.Unlock()
	if activity == nil {
		return 0
	}
	return activity.read.Load()
}

// fireUnansweredLaneSamples fires the fake clock through the unanswered ping's
// sample timers until lane closes, returning when the verdict-triggering sample
// was fired. It enforces that lane stays open until a full livenessPingTimeout
// has elapsed, and that no extra sample beyond livenessPingTimeout is accepted
// unless pre-cut bytes still queued in the socket drained into lane's activity
// counter after the ping started (resetting awaitAnswer's quiet window per ADR
// 0110 decision 10.6). That keeps the test strictly driven by the fake clock
// instead of ever falling through to go-yamux's 30 s ConnectionWriteTimeout.
func fireUnansweredLaneSamples(t *testing.T, clock *livenessClock, sess *Session, lane *yamux.Session, check livenessCheck, interval *livenessTick, beforeVerdict func()) time.Time {
	t.Helper()
	readBeforePing := sess.laneBytesRead(lane)
	interval.fire()
	timeout := time.Duration(livenessPingTimeout.Load())
	sampleMatch := func(prev *livenessTick) func(*livenessTick) bool {
		return func(k *livenessTick) bool {
			return k.s == sess && k.checked == lane && k.check == check && k.wait == livenessWaitAnswer && k != prev && k.d <= time.Duration(livenessSampleInterval.Load())
		}
	}
	elapsed := interval.d
	var last *livenessTick
	for quiet := time.Duration(0); quiet < timeout; {
		if last != nil {
			last.fire()
		}
		prev := last
		last = clock.await(t, sampleMatch(prev), "the unanswered ping's next sample")
		quiet += last.d
		elapsed += last.d
	}
	if bound := time.Duration(livenessPingInterval.Load()) + timeout; elapsed > bound {
		t.Fatalf("lane %s is judged after %s without an answer, want at most %s", check, elapsed, bound)
	}
	if lane.IsClosed() {
		t.Fatal("the lane closed before a whole timeout without an answer")
	}
	if beforeVerdict != nil {
		beforeVerdict()
	}
	lastRead := readBeforePing
	var extraQuiet time.Duration
	for {
		fired := time.Now()
		last.fire()
		next, closed := clock.awaitOrClosed(t, lane.CloseChan(), sampleMatch(last), 4*time.Second, "the dead lane to close or schedule the next sample")
		if closed {
			return fired
		}
		nowRead := sess.laneBytesRead(lane)
		if nowRead == readBeforePing {
			t.Fatalf("lane %s asked for another sample after %s with no bytes read since the ping; want verdict after %s", check, elapsed, timeout)
		}
		if nowRead > lastRead {
			lastRead = nowRead
			extraQuiet = 0
		} else {
			extraQuiet += next.d
			if extraQuiet > timeout {
				t.Fatalf("lane %s did not close after %s quiet following the last pre-cut byte (total %s)", check, extraQuiet, elapsed+next.d)
			}
		}
		elapsed += next.d
		last = next
	}
}

// silentRelayedLane is a forwarded current data lane whose agent end never
// answers: the server's end reads through the activity counter, the agent's
// end is a raw pipe the test writes yamux frames on by hand, so pings get no
// answer (as behind a full socket buffer) while the bytes the test chooses
// arrive. leg stands in for the TCP state of the connection to the forwarding member's kernel
// acknowledged; the real reader on a real connection is
// TestARelayedLaneOnARealConnectionIsJudgedByWhatItsPeerAcknowledges.
type silentRelayedLane struct {
	s        *Session
	lane     *yamux.Session
	activity *laneActivity
	agentRaw net.Conn
	clock    *livenessClock
	check    livenessCheck
}

func newSilentRelayedLane(t *testing.T, leg func() (legReading, bool)) *silentRelayedLane {
	t.Helper()
	activity := &laneActivity{leg: leg}
	return newSilentLane(t, activity, laneVia{memberRoute: true, id: "lane-770", activity: activity}, checkCurrentLane)
}

// newSilentLane is a silent current lane attached as via says, its reads
// counted by activity, checked as check.
func newSilentLane(t *testing.T, activity *laneActivity, via laneVia, check livenessCheck) *silentRelayedLane {
	t.Helper()
	h := newTestHub(t)
	clock := newLivenessClock()
	h.livenessTimer = clock.after
	ctrl, _ := yamuxPairData(t)
	pa, pb := net.Pipe()
	t.Cleanup(func() { _ = pa.Close(); _ = pb.Close() })
	go func() { _, _ = io.Copy(io.Discard, pb) }()
	s := newSession(h, ctrl, pa)
	s.NodeUUID, s.sessionID = "node-770", "sess-770"

	serverRaw, agentRaw := net.Pipe()
	t.Cleanup(func() { _ = serverRaw.Close(); _ = agentRaw.Close() })
	go func() { _, _ = io.Copy(io.Discard, agentRaw) }() // what the server writes, its pings included, is never answered
	lane, err := yamux.Server(activityConn{Conn: serverRaw, activity: activity}, laneYamuxConfig(proto.LaneData, io.Discard), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lane.Close() })
	s.attachDataVia(lane, via)
	return &silentRelayedLane{s: s, lane: lane, activity: activity, agentRaw: agentRaw, clock: clock, check: check}
}

func (l *silentRelayedLane) tick(wait livenessWait, d int64) func(*livenessTick) bool {
	return func(k *livenessTick) bool {
		return k.s == l.s && k.checked == l.lane && k.check == l.check && k.wait == wait && k.d == time.Duration(d)
	}
}

// firstSample sends the first ping and returns its first sample, not fired.
func (l *silentRelayedLane) firstSample(t *testing.T) *livenessTick {
	t.Helper()
	l.clock.await(t, l.tick(livenessWaitPing, livenessPingInterval.Load()), "the first ping").fire()
	return l.clock.await(t, l.tick(livenessWaitAnswer, livenessSampleInterval.Load()), "the ping's first sample")
}

// fireOpen fires sample and requires the same ping to get another sample,
// the lane left open; it returns that sample, not fired.
func (l *silentRelayedLane) fireOpen(t *testing.T, sample *livenessTick, what string) *livenessTick {
	t.Helper()
	sample.fire()
	next := l.clock.await(t, func(k *livenessTick) bool {
		return l.tick(livenessWaitAnswer, livenessSampleInterval.Load())(k) && k != sample
	}, "another sample of the same ping")
	if l.lane.IsClosed() {
		t.Fatalf("%s was closed", what)
	}
	return next
}

// samplesPerTimeout is how many samples make one ping timeout.
func samplesPerTimeout() int {
	return int(livenessPingTimeout.Load() / livenessSampleInterval.Load())
}

// fireUntilDead fires sample and the ones after it, requiring the lane to
// stay open until the last of samples and then close as dead, the session
// going on.
func (l *silentRelayedLane) fireUntilDead(t *testing.T, sample *livenessTick, samples int) {
	t.Helper()
	for i := 1; i < samples; i++ {
		sample = l.fireOpen(t, sample, fmt.Sprintf("a lane %d samples without progress (of %d)", i, samples))
	}
	sample.fire()
	waitFor(t, sessionEndWait, l.lane.IsClosed, "the silent lane to close")
	if got := l.s.endedFor(); got != "" {
		t.Fatalf("the session ended as %q; only its lane is dead", got)
	}
	if st := l.s.DataLaneState(); st != "detached" {
		t.Fatalf("data lane state = %q, want detached", st)
	}
}

// A forwarded current lane is judged by what it delivers as well as by its
// pings: bytes arriving on the lane (a transfer from the agent over a slow
// uplink, its pong queued behind it) restart the timeout of the same
// unanswered ping at the sample that sees them; a whole timeout after that
// with nothing delivered closes it as dead, the session going on.
//
//	go test ./internal/server/hub -count=1 -run '^TestARelayedLaneThatStillDeliversIsNotClosed$'
func TestARelayedLaneThatStillDeliversIsNotClosed(t *testing.T) {
	l := newSilentRelayedLane(t, nil)
	sample := l.firstSample(t)
	// Nothing arrives for all but the last sample of a timeout.
	for i := 1; i < samplesPerTimeout(); i++ {
		sample = l.fireOpen(t, sample, "a lane not yet a whole timeout without an answer")
	}

	// A window update for stream 0 (a session-level frame yamux reads and
	// ignores) arrives from the agent before the timeout's last sample: the
	// lane delivers, and the timeout starts again from that sample.
	update := []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := l.agentRaw.Write(update); err != nil {
		t.Fatal(err)
	}
	waitFor(t, sessionEndWait, func() bool { return l.activity.load().read >= uint64(len(update)) }, "the bytes to arrive")
	sample = l.fireOpen(t, sample, "a lane that delivered during the timeout")

	// Nothing arrives for a whole timeout after it: the lane is dead.
	l.fireUntilDead(t, sample, samplesPerTimeout())
}

// The leg between the leader and the forwarding member, with TCP readings the
// test sets: each signal on its own restarts the timeout of the same
// unanswered ping at the sample that sees it (an acknowledgement within
// legAckFresh; a shut window whose last probe was answered), and the lane is
// closed a whole timeout after the leg last answered. A stale
// acknowledgement, a shut window whose probe went unanswered, or a reading
// that fails leave the ping alone to judge. The same rules on real TCP
// connections, with a real cut, are in relay_lane_leg_netns_linux_test.go.
//
//	go test ./internal/server/hub -count=1 -run '^TestARelayedLaneIsJudgedByItsLegToTheForwardingMember$'
func TestARelayedLaneIsJudgedByItsLegToTheForwardingMember(t *testing.T) {
	type leg struct {
		mu sync.Mutex
		r  legReading
		ok bool
	}
	newLeg := func() (*leg, func() (legReading, bool)) {
		l := &leg{r: legReading{lastAck: time.Hour}, ok: true}
		return l, func() (legReading, bool) {
			l.mu.Lock()
			defer l.mu.Unlock()
			return l.r, l.ok
		}
	}
	set := func(l *leg, r legReading, ok bool) {
		l.mu.Lock()
		l.r, l.ok = r, ok
		l.mu.Unlock()
	}
	cut := legReading{lastAck: time.Hour}

	for _, tc := range []struct {
		name    string
		reading legReading
	}{
		{"acknowledgement within the freshness", legReading{lastAck: legAckFresh}},
		{"shut window, last probe answered", legReading{lastAck: time.Minute, windowKnown: true, shutAndAnswered: true}},
	} {
		t.Run(tc.name+" keeps the lane", func(t *testing.T) {
			state, read := newLeg()
			l := newSilentRelayedLane(t, read)
			sample := l.firstSample(t)
			for i := 0; i < 2*samplesPerTimeout(); i++ {
				set(state, tc.reading, true)
				sample = l.fireOpen(t, sample, "a lane whose leg answers")
			}
			// The cut: from here the leg answers nothing.
			set(state, cut, true)
			l.fireUntilDead(t, sample, samplesPerTimeout())
		})
	}

	for _, tc := range []struct {
		name    string
		reading legReading
		ok      bool
	}{
		{"acknowledgement older than the freshness", legReading{lastAck: legAckFresh + time.Millisecond}, true},
		{"shut window, probe unanswered", legReading{lastAck: time.Minute, windowKnown: true}, true},
		{"reading fails", legReading{lastAck: 0}, false},
	} {
		t.Run(tc.name+" leaves the ping to judge", func(t *testing.T) {
			state, read := newLeg()
			set(state, tc.reading, tc.ok)
			l := newSilentRelayedLane(t, read)
			l.fireUntilDead(t, l.firstSample(t), samplesPerTimeout())
		})
	}

	t.Run("no reader leaves the ping and the bytes read to judge", func(t *testing.T) {
		l := newSilentRelayedLane(t, nil)
		l.fireUntilDead(t, l.firstSample(t), samplesPerTimeout())
	})
}

// The attach line says whether another member forwarded the lane, so a
// lane's path can be confirmed from the log (ADR 0110 decision 10).
func TestTheAttachLineSaysWhetherTheLaneCameOverTheMemberRoute(t *testing.T) {
	for _, tc := range []struct {
		name string
		via  laneVia
		want string
	}{
		{"forwarded by another member", laneVia{memberRoute: true, id: "lane-a", activity: &laneActivity{}}, "via_member_route=true"},
		{"direct", laneVia{}, "via_member_route=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHub(t)
			logs := &retireLog{}
			h.log = slog.New(slog.NewTextHandler(logs, nil))
			ctrl, _ := yamuxPairData(t)
			pa, pb := net.Pipe()
			t.Cleanup(func() { _ = pa.Close(); _ = pb.Close() })
			go func() { _, _ = io.Copy(io.Discard, pb) }()
			s := newSession(h, ctrl, pa)
			s.NodeUUID = "node-attach"
			lane, _ := yamuxPairData(t)
			s.attachDataVia(lane, tc.via)
			t.Cleanup(func() { s.End(endStopping) })

			lines := logs.lines("data lane attached")
			if len(lines) != 1 || !strings.Contains(lines[0], tc.want) || !strings.Contains(lines[0], "node=node-attach") {
				t.Fatalf("attach lines = %q, want one with %s", lines, tc.want)
			}
		})
	}
}

// A lane whose agent answers its ping before the first sample costs no
// TCP_INFO read: the reading a ping starts from is the bytes read only, and
// the leg is read only at a sample (ADR 0110 decision 10.6, the cost).
//
//	go test ./internal/server/hub -count=1 -run '^TestAnAnsweredPingReadsNoLeg$'
func TestAnAnsweredPingReadsNoLeg(t *testing.T) {
	h := newTestHub(t)
	clock := newLivenessClock()
	h.livenessTimer = clock.after
	ctrl, _ := yamuxPairData(t)
	pa, pb := net.Pipe()
	t.Cleanup(func() { _ = pa.Close(); _ = pb.Close() })
	go func() { _, _ = io.Copy(io.Discard, pb) }()
	s := newSession(h, ctrl, pa)
	s.NodeUUID, s.sessionID = "node-770", "sess-770"

	reads := &atomic.Int32{}
	activity := &laneActivity{leg: func() (legReading, bool) {
		reads.Add(1)
		return legReading{lastAck: time.Hour}, true
	}}
	serverRaw, agentRaw := net.Pipe()
	t.Cleanup(func() { _ = serverRaw.Close(); _ = agentRaw.Close() })
	lane, err := yamux.Server(activityConn{Conn: serverRaw, activity: activity}, laneYamuxConfig(proto.LaneData, io.Discard), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lane.Close() })
	agent, err := yamux.Client(agentRaw, laneYamuxConfig(proto.LaneData, io.Discard), nil) // answers pings
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agent.Close() })
	s.attachDataVia(lane, laneVia{memberRoute: true, id: "lane-770", activity: activity})

	ofLane := func(k *livenessTick) bool {
		return k.s == s && k.checked == lane && k.check == checkCurrentLane && k.wait == livenessWaitPing
	}
	// Each round asks for two timers: the ping's first sample, cancelled when
	// the pong comes, and the wait before the next ping.
	for i := 1; i <= 3; i++ {
		clock.await(t, ofLane, "the next ping").fire()
		waitFor(t, sessionEndWait, func() bool { return clock.timers(lane) >= 1+2*i }, "the pong and the wait for the next ping")
	}
	if n := reads.Load(); n != 0 {
		t.Fatalf("%d TCP_INFO reads for pings answered before their first sample, want 0", n)
	}
	if lane.IsClosed() {
		t.Fatal("a lane whose agent answers was closed")
	}
}
