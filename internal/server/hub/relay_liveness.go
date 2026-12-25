package hub

import (
	"sync/atomic"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A session another member relays reaches the leader over that member's
// member-route connection: the relay (agent_relay.go) terminates the agent's
// connection and runs a yamux of its own to the leader. When that connection
// stops carrying, nothing else on the leader notices before the yamux
// keepalive gives up (yamux.go: a ping every 10 s, 30 s for its answer), and
// until then streams keep opening on the session's lanes and hang (ADR 0110
// decision 10, GWKS-708). So the leader pings the session's own yamux, which
// the relay answers, and ends the session as relay_lost when a ping goes
// unanswered: at most livenessPingInterval plus livenessPingTimeout after the
// last answer, the same order as the entry member's own verdict on its route
// (ADR 0106).
//
// A data lane another member forwards is pinged the same way, whether it is
// the session's current lane or one retiring (lane_retire.go). The current
// lane is checked on its own because it need not take the session's path:
// the entry hands each of an agent's connections to a member of its own
// choosing, so the control connection may reach the leader directly or
// through a member that still carries while the lane goes through one that
// does not. Such a session answers its pings and is never ended, and without
// its own check the lane would hang every inference stream of the node until
// the forwarding member's verdict on its route or the yamux keepalive (ADR
// 0110 decision 10.6, GWKS-770). A current lane that stops answering is
// closed as dead and the agent is told over its control connection to dial
// a new one (watchCurrentLane); a retiring one is closed, since the tunnels
// it is kept for cannot finish on a dead path, and a retirement has no time
// limit otherwise (ADR 0096). Outside a cluster member no check runs on a
// connection that reached the leader directly: its pings cross the agent's
// own network, where 3 s without an answer is a slow uplink as often as a
// dead one, and the yamux keepalive stays its judge.
//
// Direct lanes on a cluster member are checked all the same — both while
// current and while retiring (lane_retire.go) — whichever way the session's
// control connection came (directly, through the member's own in-process
// relay, or relayed by another member). Without it a cut between the leader
// and the agent holds every request on the lane until the session's keepalive
// ends the lane, 30-40 s, while a forwarded lane answers within 5 s; which
// member the agent reaches is the entry's choice, not the user's (ADR 0110
// decision 10.8, GWKS-820; the relayed control connection since 2026-12-08,
// GWKS-783; direct retiring lanes, GWKS-885). It counts only the pong and the
// bytes the lane delivers, not the peer's kernel: behind a proxy entry the
// peer is the proxy, which keeps acknowledging after the agent's side of it is
// cut. An agent stalled for a few seconds loses its lane, and redials when it
// resumes.
//
// No value is stretched by the storage tier: no storage is on the path.

// livenessPingInterval is the wait between one answered ping and the next,
// and livenessPingTimeout how long a ping may go unanswered. A test lengthens
// the timeout, so a slow scheduler does not pass for a dead path.
//
// A check that also counts what the lane moves (laneActivity) samples it
// every livenessSampleInterval while a ping is outstanding, and judges the
// lane dead once livenessPingTimeout passes from the ping or from the last
// sample that showed progress, with no answer in between. Progress made
// before a cut is seen by the first sample after it, so the verdict comes at
// most livenessPingInterval (no ping outstanding at the cut) or
// livenessSampleInterval (one outstanding) plus livenessPingTimeout after the
// last progress, however busy the lane was (ADR 0110 decision 10.6).
var (
	livenessPingInterval   atomic.Int64 // time.Duration
	livenessPingTimeout    atomic.Int64 // time.Duration
	livenessSampleInterval atomic.Int64 // time.Duration
)

func init() {
	livenessPingInterval.Store(int64(time.Second))
	livenessPingTimeout.Store(int64(3 * time.Second))
	livenessSampleInterval.Store(int64(time.Second))
}

// livenessCheck names what a liveness check watches.
type livenessCheck string

const (
	// checkRelayedSession is a relayed session's own connection (watchRelay).
	checkRelayedSession livenessCheck = "relayed_session"
	// checkCurrentLane is a session's current data lane that another member
	// forwards (watchCurrentLane).
	checkCurrentLane livenessCheck = "current_lane"
	// checkRetiringLane is a retiring data lane that another member forwards,
	// or a retiring direct data lane on a cluster member (drainRetiredLane,
	// GWKS-885).
	checkRetiringLane livenessCheck = "retiring_lane"
	// checkDirectLane is a session's current data lane that reached this
	// cluster member directly (watchCurrentLane, ADR 0110 decision 10.8).
	checkDirectLane livenessCheck = "direct_lane"
)

// livenessWait distinguishes a check's inter-ping wait (awaitSilence) from
// its per-ping sample/timeout wait (awaitAnswer) so tests using livenessTimer
// never mistake a sample timer for the next ping interval when both share the
// same duration.
type livenessWait uint8

const (
	livenessWaitPing livenessWait = iota + 1
	livenessWaitAnswer
)

// livenessTimer is a timer of a liveness check: the channel it fires on and a
// stop. A Hub's livenessTimer, set only by tests, makes them instead of the
// runtime; it is told which session, which of its yamux sessions, which check
// and which wait asks for it.
type livenessTimer func(s *Session, checked *yamux.Session, check livenessCheck, wait livenessWait, d time.Duration) (<-chan time.Time, func() bool)

func (s *Session) livenessAfter(checked *yamux.Session, check livenessCheck, wait livenessWait, d time.Duration) (<-chan time.Time, func() bool) {
	if s.hub != nil && s.hub.livenessTimer != nil {
		return s.hub.livenessTimer(s, checked, check, wait, d)
	}
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// awaitSilence pings checked, one ping livenessPingInterval after the last
// was answered, and returns true once one is not answered within
// livenessPingTimeout. With activity, the timeout runs from the ping or from
// the last sample in which the lane progressed (laneProgress.progressedSince),
// sampled every livenessSampleInterval: it returns true once a whole timeout
// passes with neither the answer nor progress.
// It returns false when stop closes or checked shuts down first: whatever
// ended it decides what follows.
//
// A ping still unanswered when it returns true goes on in its own goroutine
// until checked shuts down, which the caller then does.
func (s *Session) awaitSilence(checked *yamux.Session, check livenessCheck, activity *laneActivity, stop <-chan struct{}) bool {
	for {
		wait, cancel := s.livenessAfter(checked, check, livenessWaitPing, time.Duration(livenessPingInterval.Load()))
		select {
		case <-stop:
			cancel()
			return false
		case <-checked.CloseChan():
			cancel()
			return false
		case <-wait:
		}
		answered := make(chan error, 1)
		seen := activity.mark()
		go func() {
			_, err := checked.Ping()
			answered <- err
		}()
		if silent, done := s.awaitAnswer(checked, check, activity, seen, answered, stop); done {
			return silent
		}
	}
}

// awaitAnswer waits for one ping's answer (see awaitSilence). done is false
// once it is answered; otherwise silent says whether the ping went
// unanswered, and false that stop closed or checked shut down. seen is the
// lane's reading when the ping was sent.
//
// The time without an answer or progress is counted in the timers' own
// durations, so a test that fires them fires the whole timeout.
func (s *Session) awaitAnswer(checked *yamux.Session, check livenessCheck, activity *laneActivity, seen laneProgress, answered <-chan error, stop <-chan struct{}) (silent, done bool) {
	timeout := time.Duration(livenessPingTimeout.Load())
	step := timeout
	if activity != nil {
		step = min(time.Duration(livenessSampleInterval.Load()), timeout)
	}
	var quiet time.Duration // since the ping, or since the lane last progressed
	for {
		d := min(step, timeout-quiet)
		deadline, cancel := s.livenessAfter(checked, check, livenessWaitAnswer, d)
		select {
		case <-stop:
			cancel()
			return false, true
		case err := <-answered:
			cancel()
			if err != nil {
				// Shut down, or go-yamux's own ping timeout ran out first
				// (a timer a test holds back): only the latter is silence.
				return !checked.IsClosed(), true
			}
			return false, false
		case <-deadline:
		}
		quiet += d
		if activity != nil {
			if now := activity.load(); now.progressedSince(seen) {
				seen, quiet = now, 0 // the lane progressed: not silent yet
			}
		}
		if quiet >= timeout {
			return true, true
		}
	}
}

// watchRelay ends a relayed session whose member-route connection stopped
// answering, as relay_lost; it returns when the session ends for any reason.
// ServeWS runs it, counted in the session work, for a connection the member
// route marked as relayed.
func (s *Session) watchRelay() {
	if s.awaitSilence(s.ysess, checkRelayedSession, nil, s.closed) {
		s.endLostRelay()
	}
}

// watchCurrentLane closes lane, the session's current data lane that another
// member forwards (or, on a cluster member, a direct one; see check), once it
// stops answering pings, and asks the agent over the control connection for
// a new one (proto.TDataLaneLost, naming the lane by the id its ack gave it).
// It returns when
// the lane closes or stops being the session's (current closes: it was
// replaced, or the session ended), whichever comes first; what took it off
// decides what becomes of it then.
//
// A forwarded lane is judged on the leg between the leader and the
// forwarding member, not on the agent's own network (laneActivity): a pong, a
// byte read, or the forwarding member's kernel still answering on the
// connection keeps it, however late the agent's pong. A direct one is judged
// on the pong and the bytes read alone.
//
// The lane is closed as lane_dead and the session goes on (ADR 0024): tunnels
// on the lane fail at once with the retryable ErrDataLaneUnavailable, and an
// open waits for the agent's next lane (awaitDataLane). Closing it alone does
// not reach the agent: on the cut path no close is delivered, and the agent's
// end of the lane, forwarded by a member that has not judged its own route,
// looks alive (behind a proxy entry, the proxy's end of a direct lane
// likewise). The notice travels the control connection, which carries, or the
// session's own check (watchRelay) ends the session instead. An agent that
// predates the notice ignores it; its lane is found dead when the forwarding
// member's verdict closes the forwarded connection, or, for a direct lane,
// by the agent's own keepalive.
//
// check says which lane it is: checkCurrentLane for one another member
// forwards, checkDirectLane for a direct lane on a cluster member (decision
// 10.8), whose activity carries no leg reading, so
// only the pong and the bytes read keep it.
func (s *Session) watchCurrentLane(lane *yamux.Session, laneID string, check livenessCheck, activity *laneActivity, current <-chan struct{}) {
	if !s.awaitSilence(lane, check, activity, current) {
		return
	}
	if !s.detachDataIfCurrent(lane) {
		// Taken off meanwhile: a retirement pings it on its own, an end
		// closed it.
		return
	}
	msg := "relayed data lane stopped answering on the member route; closed it and asked the agent for a new one"
	if check == checkDirectLane {
		msg = "direct data lane stopped answering; closed it and asked the agent for a new one"
	}
	s.hub.log.Warn(msg,
		"node", s.NodeUUID, "session_id", s.sessionID, "lane_id", laneID, "unanswered_for", time.Duration(livenessPingTimeout.Load()))
	if err := s.send(proto.TDataLaneLost, 0, proto.DataLaneLost{LaneID: laneID}); err != nil {
		s.hub.log.Debug("data lane lost notice not sent", "node", s.NodeUUID, "err", err)
	}
}

// endLostRelay ends the session as relay_lost: its current data lane is
// closed, not retired, so the tunnels on it fail at once with the retryable
// ErrDataLaneUnavailable, and opens wait for the node's next session (End,
// endPolicies).
func (s *Session) endLostRelay() {
	s.hub.log.Warn("relayed agent session stopped answering on the member route; ending it",
		"node", s.NodeUUID, "session_id", s.sessionID, "remote", s.remote,
		"unanswered_for", time.Duration(livenessPingTimeout.Load()))
	s.End(endRelayLost)
}
