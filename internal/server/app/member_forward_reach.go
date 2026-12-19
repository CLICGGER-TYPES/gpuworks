//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// A member that does not lead is ready only while it can hand business to
// the leader (docs/adr/0106-follower-readiness-follows-the-forward-path.md).
// It asks the leader's member route on an interval, on the same transport
// its forwarded requests use, and keeps the verdict in one atomic value:
// readiness and business read that, so no request waits for the network.

// memberReachPath is the probe: the member reached answers 204 when it leads,
// and 503 with refusal not_the_leader when it does not.
const memberReachPath = memberRoutePrefix + "reach"

const (
	// memberReachInterval is how often a member that does not lead probes the
	// leader's route, and memberReachTimeout how long one probe may take.
	// Neither is stretched by the storage tier: the probe touches no storage
	// (a dial, TLS and one read of the observed leader), and a cut route must
	// be judged in seconds at every tier. What an election needs is kept by
	// the floor on refused runs instead (memberReachDropAfter; ADR 0106
	// decision 6).
	memberReachInterval = 2 * time.Second
	memberReachTimeout  = 2 * time.Second
	// memberReachFailuresDown consecutive failed probes to the same leader
	// make its route down; one success makes it up again.
	memberReachFailuresDown = 2
)

// memberReachDropAfter is as long as an election can keep a dead leader
// looking fresh (memberLeaderFresh, stretched by the tier), counted from the
// first failed probe of a run (ADR 0106 decision 6). A run of refused probes
// is judged down no earlier: a killed leader's route refuses at once while
// the followers still see it lead, and judging it then would take every
// follower out of readiness and drop its relayed agent sessions during the
// election. An unrefused failure (a dropped route / timeout or 403) is judged
// down on its memberReachFailuresDown-th failure without the floor, and
// relayed agent sessions end immediately on that down verdict so agents
// re-register through another member within seconds at every storage tier
// (GWKS-826).
func memberReachDropAfter() time.Duration {
	return cluster.ProcessStorageTier().Stretch(memberLeaderFresh)
}

// memberReach is the verdict on the route to one leader. A leader with no
// verdict yet counts as reachable: a new leader is probed at once, and an
// election does not by itself take a member out of readiness.
type memberReach struct {
	leader   uint64
	failures int
	down     bool
	// unrefused says a failure of this run was not a refusal (a timeout, a
	// failure on this member's side, the leader's 403): such a run is judged
	// on its memberReachFailuresDown-th failure, without the floor.
	unrefused bool
	// failingSince is when the first failed probe of this run started;
	// dropped says the relayed sessions were ended for this outage.
	failingSince time.Time
	dropped      bool
}

// memberReachVerdict holds a member's route verdict (memberReach; nil while
// there is none). It lives for the member process, not for one business
// generation: a generation rebuilt in the process, when new member material
// is installed, borrows the member's holder, so a route judged down stays
// down, with its run of failures, until a probe reaches the leader or
// another leader is observed (ADR 0106 decisions 3 and 6; GWKS-959). Only
// one generation probes at a time: the next is activated after the previous
// one has withdrawn its member route.
type memberReachVerdict struct {
	atomic.Pointer[memberReach]
}

// forNewRelay clears dropped, which says the relayed sessions of the
// generation that judged the outage were ended: a new generation relays
// through a relay of its own, whose sessions are ended on the verdict as
// before. Called before the new generation's probe loop starts.
func (v *memberReachVerdict) forNewRelay() {
	for {
		reach := v.Load()
		if reach == nil || !reach.dropped {
			return
		}
		next := *reach
		next.dropped = false
		if v.CompareAndSwap(reach, &next) {
			return
		}
	}
}

// current is the verdict now; nil on a nil holder, which a forwarder built
// without newMemberForward has.
func (v *memberReachVerdict) current() *memberReach {
	if v == nil {
		return nil
	}
	return v.Load()
}

// leaderUnreachable reports that the route to leader is judged down.
func (f *memberForward) leaderUnreachable(leader uint64) bool {
	reach := f.reach.current()
	return reach != nil && reach.leader == leader && reach.down
}

// lastObservedLeader is the leader this member last observed, however long
// ago, or 0 before any observation.
func (f *memberForward) lastObservedLeader() uint64 {
	if observation := f.observed.Load(); observation != nil {
		return observation.leader
	}
	return 0
}

// reachTargetLeader is the leader whose route the probe loop watches: the
// observed leader while fresh, or the last observed leader while none is
// known (ADR 0106 decision 5).
func (f *memberForward) reachTargetLeader() uint64 {
	if leader, known := f.observedLeader(); known {
		return leader
	}
	return f.lastObservedLeader()
}

// stillReachTarget reports whether leader is still the leader this member's
// reach verdict belongs to. When no observation has ever been recorded
// (direct probeLeaderOnce tests), it returns true so the probe still records
// its verdict.
func (f *memberForward) stillReachTarget(leader uint64) bool {
	current := f.reachTargetLeader()
	return current == 0 || current == leader
}

// refuseAgentWithoutRoute answers a new agent control connection at once
// when its session could not reach the leader through this member: the
// route to the leader is judged down (leader_unreachable), or no leader is
// observed now and the route to the one last observed is judged down
// (no_known_leader, the code business gets in that state too, ADR 0109
// decision 3). Unlike readiness it does not wait for a known leader: the
// relay would hold the connection until the route carries again, and the
// agent would not dial another member meanwhile.
func (f *memberForward) refuseAgentWithoutRoute(w http.ResponseWriter, r *http.Request) bool {
	leader, known := f.observedLeader()
	refusal := refusalLeaderUnreachable
	if !known {
		leader, refusal = f.lastObservedLeader(), refusalNoKnownLeader
	}
	if leader == 0 || leader == f.memberID() || !f.leaderUnreachable(leader) {
		return false
	}
	f.refusals.refuse(w, r, refusal)
	return true
}

// refuseUnreachableLeader answers a request on the public listener at once
// when this member does not lead and its route to the leader is down: a
// readiness probe and business both get 503 leader_unreachable. Without a
// known leader it does nothing; business is refused further on and
// readiness stays as it is (an election takes every member's leader away).
func (f *memberForward) refuseUnreachableLeader(w http.ResponseWriter, r *http.Request) bool {
	if !f.routeDown() {
		return false
	}
	f.refusePublic(w, r, refusalLeaderUnreachable)
	return true
}

// routeDown reports that this member does not lead and its route to the
// leader it observes is judged down.
func (f *memberForward) routeDown() bool {
	if !f.routed() {
		return false
	}
	leader, known := f.observedLeader()
	return known && leader != f.memberID() && f.leaderUnreachable(leader)
}

// businessRefusal is the refusal readiness and business both get on the
// public listener from this member's forward path, before either is served:
// leader_unreachable while the route to the leader is down, clock_skew while
// the clock verdict is closed; empty otherwise. The member's own answers
// (member health, upgrade progress) read it, so they do not say ready while
// readiness refuses (GWKS-674). Nil has none.
func (f *memberForward) businessRefusal() string {
	switch {
	case f == nil:
		return ""
	case f.routeDown():
		return refusalLeaderUnreachable
	case f.closedClock() != nil:
		return refusalClockSkew
	}
	return ""
}

// serveReach is the leader's end of the probe, after the peer's admission.
func (f *memberForward) serveReach(w http.ResponseWriter, r *http.Request) {
	if memberCallOf(r.Context()) != memberCallOwn {
		// Only a member's own call is answered; the route decided the kind.
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// Both answers carry this member's clock: the prober measures its
	// offset from it (member_clock_skew.go).
	f.stampMemberClock(w)
	if leader, known := f.observedLeader(); known && leader == f.memberID() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Not counted as a refusal: no business was asked for.
	w.Header().Set(businessRefusalHeader, refusalNotTheLeader)
	http.Error(w, "member does not lead", http.StatusServiceUnavailable)
}

// probeLeaderRoute keeps the verdict on the route to the observed leader
// current until ctx ends.
func (f *memberForward) probeLeaderRoute(ctx context.Context) {
	interval := memberReachInterval
	ticker := time.NewTicker(memberLeaderObserveInterval)
	defer ticker.Stop()
	var former formerLeaderWatcher
	defer former.wait()
	var currentLeader uint64
	var probed uint64
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		leader, known := f.observedLeader()
		if !known {
			// An observation that ages out is not a new leader: the route to
			// the leader last observed is still the one the relayed sessions
			// need, and its verdict stands. A member cut into the minority
			// loses its view of the leader about as soon as the route is
			// judged down; dropping the verdict then would leave the agents
			// it relays on it until the cut heals (ADR 0106 decision 5).
			// Its clock is not measured meanwhile (ADR 0109 decision 12).
			leader = f.lastObservedLeader()
		}
		if leader == 0 {
			// Nothing observed yet: a generation just built, before its first
			// observation. The verdict it borrowed is the member's and
			// stands; the first leader observed is probed at once.
			continue
		}
		former.cancel(leader)
		if currentLeader != 0 && currentLeader != leader {
			former.watchFormer(ctx, f, currentLeader, leader)
		}
		currentLeader = leader
		for _, formerID := range f.takeFormerLeaders(leader) {
			former.watchFormer(ctx, f, formerID, leader)
		}
		if leader == f.memberID() {
			// This member serves business itself.
			f.reach.Store(nil)
			probed = 0
			if known {
				// This member is the clocks' reference now.
				f.forgetMemberClock()
			}
			continue
		}
		// A new leader is probed at once, the same one on the interval.
		if leader != probed || time.Since(last) >= interval {
			probed, last = leader, time.Now()
			f.probeLeader(ctx, leader, known)
		}
		if !f.stillReachTarget(leader) {
			// Another leader was observed while the probe ran; do not judge
			// or drop relayed sessions for the superseded leader.
			continue
		}
		f.judgeRefusedRunAtFloor(leader)
		f.dropRelayedSessionsAfterOutage(leader)
	}
}

// dropRelayedSessionsAfterOutage ends the agent sessions this member relays
// once the route to leader, still the leader observed (or the leader last
// observed, while none is known now), is judged down. The agents cannot reach
// the leader through this member, and an entry layer that marks the member
// down (or a VIP still pointing here while the route is cut) leaves their
// sessions open; ended, they dial the entry again, and new ones are refused
// here while the route stays down. A run of refused probes (leader process
// killed) stays below the down verdict until memberReachDropAfter (judgeable),
// so a new leader observed during an election still moves the sessions without
// dropping them (ADR 0106 decision 6). An unrefused outage (cut route /
// dropped packets) drops relayed sessions immediately on the down verdict
// instead of holding them until the stretched floor (GWKS-826).
func (f *memberForward) dropRelayedSessionsAfterOutage(leader uint64) {
	reach := f.reach.current()
	if f.agents == nil || reach == nil || reach.leader != leader || !reach.down || reach.dropped ||
		!f.stillReachTarget(leader) {
		return
	}
	next := *reach
	next.dropped = true
	f.reach.Store(&next)
	dropped := f.agents.relay.DropAll()
	if f.log != nil {
		f.log.Warn("ended the agent sessions relayed to a database leader this member cannot reach",
			"leader", leader, "this_member", f.memberID(), "agent_sessions_closed", dropped,
			"failing_for_ms", time.Since(reach.failingSince).Milliseconds())
	}
}

// probeLeaderOnce asks leader's route once and records the verdict and the
// clock sample.
func (f *memberForward) probeLeaderOnce(ctx context.Context, leader uint64) {
	f.probeLeader(ctx, leader, true)
}

// probeLeader asks leader's route once and records the verdict; the clock
// sample only when measureClock is set, which the probe loop sets while
// leader is the one observed now.
func (f *memberForward) probeLeader(ctx context.Context, leader uint64, measureClock bool) {
	started := time.Now()
	closed, judged := 0, false
	proxy := f.proxyTo(leader)
	f.mu.Lock()
	address := f.routes[leader]
	f.mu.Unlock()
	failure, answered := reachOtherFailure, true
	var clock memberClockSample
	if proxy != nil {
		failure, answered, clock = f.askReach(ctx, proxy, address)
	}
	reached := failure == reachNotFailed
	if ctx.Err() != nil {
		return
	}
	if !answered {
		// The member asked does not lead: neither the route verdict nor
		// the clock verdict learns anything about the leader from it.
		return
	}
	if !f.stillReachTarget(leader) {
		// Another leader was observed while this probe was in flight: discard
		// its stale clock and route verdict instead of overwriting or closing
		// routes for a superseded leader.
		return
	}
	// Every other probe counts for the clock, a probe without a sample too,
	// unless no leader is observed now: the window then does not move, and
	// the samples and the level stand (ADR 0109 decision 12).
	if measureClock {
		f.noteMemberClock(leader, clock)
	}
	previous := f.reach.Load()
	next := &memberReach{leader: leader}
	if previous != nil && previous.leader == leader {
		*next = *previous
	}
	if reached {
		next.failures, next.down, next.failingSince, next.dropped, next.unrefused = 0, false, time.Time{}, false, false
	} else {
		if next.failures == 0 {
			next.failingSince = started
		}
		next.failures++
		if failure != reachRefused {
			next.unrefused = true
		}
		judged = !next.down && next.judgeable()
		if judged {
			next.down = true
		}
		if proxy != nil {
			// Business must not land on a connection the route no longer
			// carries, and a member the leader did not admit on this
			// connection asks again on a new one (admission is decided once
			// per connection).
			if transport, ok := proxy.Transport.(*http.Transport); ok {
				transport.CloseIdleConnections()
			}
		}
	}
	if !f.stillReachTarget(leader) {
		return
	}
	f.reach.Store(next)
	f.counted.Store(leader)
	if reached {
		f.hold.reconsider("route_up")
	}
	if judged {
		closed = f.closeRouteTo(leader)
	}
	wasDown := previous != nil && previous.leader == leader && previous.down
	if f.log == nil {
		return
	}
	switch {
	case next.down && !wasDown:
		f.logRouteDown(leader, next, closed)
	case !next.down && wasDown:
		f.log.Info("route to the database leader carries again; this member is ready", "leader", leader, "this_member", f.memberID())
	}
}

// judgeable reports whether a failing run has earned the down verdict: its
// memberReachFailuresDown-th failure, and for a run of refusals only, also
// the floor after its first failed probe started (memberReachDropAfter).
func (r *memberReach) judgeable() bool {
	if r.failures < memberReachFailuresDown {
		return false
	}
	return r.unrefused || time.Since(r.failingSince) >= memberReachDropAfter()
}

// judgeRefusedRunAtFloor gives a run of refused probes to leader, still the
// leader observed, its down verdict once the floor has passed, between
// probes: the floor rarely falls on a probe.
func (f *memberForward) judgeRefusedRunAtFloor(leader uint64) {
	reach := f.reach.current()
	if reach == nil || reach.leader != leader || reach.down || !reach.judgeable() || !f.stillReachTarget(leader) {
		return
	}
	next := *reach
	next.down = true
	if !f.reach.CompareAndSwap(reach, &next) {
		return // a probe recorded meanwhile; the next tick looks again
	}
	closed := f.closeRouteTo(leader)
	if f.log != nil {
		f.logRouteDown(leader, &next, closed)
	}
}

// closeRouteTo closes every connection this member dialed to leader, once
// the route is judged down. A request in flight must not wait on one: the
// verdict, stored first so that no forward dials again into the cut, closes
// them all. Each forward on them is answered 503 leader_unreachable before
// its answer started, and a relay's session attaches again (ADR 0110
// decision 10). The socket bound (member_route_conns.go) usually closes them
// first; this covers a path the kernel still takes for live.
func (f *memberForward) closeRouteTo(leader uint64) int {
	f.mu.Lock()
	dialed := f.dialed[leader]
	f.mu.Unlock()
	if dialed == nil {
		return 0
	}
	return dialed.closeAll()
}

func (f *memberForward) logRouteDown(leader uint64, reach *memberReach, closed int) {
	f.log.Warn("route to the database leader is down; this member is not ready and refuses business until it carries again",
		"leader", leader, "this_member", f.memberID(), "failed_probes", reach.failures, "only_refused", !reach.unrefused,
		"failing_for_ms", time.Since(reach.failingSince).Milliseconds(), "connections_closed", closed)
}

// askReach sends one probe on the forward transport and classifies the
// answer as ADR 0109 decision 1 (Route) does, and a failure by its kind (ADR
// 0106 decision 6, reachFailureOf):
//   - no answer (a failed dial, TLS handshake or exchange, a timeout) is a
//     failure: the route does not carry; refused when the peer answered no,
//     another failure when nothing answered in time or this member failed
//     before the dial;
//   - 403 is another failure: the leader does not admit this member on the
//     route, so business forwarded on it gets 403;
//   - a 503 with a refusal code says only that the member reached does not
//     lead or does not know who does: answered is false and the last
//     verdict stands, so a leader whose own observation went stale does
//     not take every follower down with it;
//   - any other answer came back over the route, so it carries: 204 is the
//     leader's yes, and a leader whose executable predates the probe
//     answers its unknown path 400 or 404 (a rolling upgrade that reaches
//     the followers first).
//
// sample is this member's clock offset from the answering member's; it is
// measured only when the answer carried that member's clock and came back
// within memberClockMaxRoundTrip.
func (f *memberForward) askReach(ctx context.Context, proxy *httputil.ReverseProxy, address string) (failure reachFailure, answered bool, sample memberClockSample) {
	if address == "" {
		return reachOtherFailure, true, sample
	}
	attempt, cancel := context.WithTimeout(withMemberReachProbe(ctx), memberReachTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(attempt, http.MethodGet, "https://"+address+memberReachPath, nil)
	if err != nil {
		return reachOtherFailure, true, sample
	}
	sent := f.wallNow()
	monoSent := time.Now()
	response, err := proxy.Transport.RoundTrip(request)
	received := f.wallNow()
	monoReceived := time.Now()
	if err != nil {
		if attempt.Err() != nil {
			// Out of time: whatever the error says, nothing answered in time.
			return reachOtherFailure, true, sample
		}
		return reachFailureOf(err), true, sample
	}
	response.Body.Close()
	sample, _ = memberClockSampleOf(sent, received, response.Header.Get(enrollment.ClusterDiagnosticsClockHeader))
	if sample.measured {
		sample.monoAt = monoSent.Add(monoReceived.Sub(monoSent) / 2)
	}
	switch {
	case response.StatusCode == http.StatusForbidden:
		return reachOtherFailure, true, sample
	case response.StatusCode == http.StatusServiceUnavailable && response.Header.Get(businessRefusalHeader) != "":
		return reachOtherFailure, false, sample
	default:
		return reachNotFailed, true, sample
	}
}
