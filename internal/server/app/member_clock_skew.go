//go:build linux && dqlite

package app

import (
	"net/http"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The member clock verdict (member_clock_offset.go) on the member route: the
// leader stamps its answers to the reach probe with its wall clock, a member
// that does not lead samples its offset on each probe, and while the verdict
// is closed readiness and business answer 503 CLUSTER_CLOCK_SKEW. The leader
// is the reference and never judges itself.

// memberClockVerdict holds a member's clock verdict (memberClock; nil while
// there is none). It lives for the member process, not for one business
// generation: a generation rebuilt in the process, when new member material
// is installed, borrows the member's holder, and its probes continue the
// same window. Decision 12 forgets a verdict only by its two thresholds or a
// new reference, and a rebuilt business stack is neither (GWKS-958). Only
// one generation probes at a time: the next is activated after the previous
// one has withdrawn its member route.
type memberClockVerdict struct {
	atomic.Pointer[memberClock]
}

// current is the verdict now; nil on a nil holder, which a forwarder built
// without newMemberForward has.
func (v *memberClockVerdict) current() *memberClock {
	if v == nil {
		return nil
	}
	return v.Load()
}

// wallNow is this member's wall clock: the clock its expiry comparisons use.
func (f *memberForward) wallNow() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

// stampMemberClock puts this member's wall clock on a reach answer, in the
// header and format a diagnostics part carries it.
func (f *memberForward) stampMemberClock(w http.ResponseWriter) {
	w.Header().Set(enrollment.ClusterDiagnosticsClockHeader, f.wallNow().UTC().Format(time.RFC3339Nano))
}

// noteMemberClock records what one probe of leader's route said about the
// clocks; sample is not measured when the probe gave none. Such a probe
// still takes its place in the window, so a verdict that stops being
// measured is forgotten, and a verdict against another leader is dropped:
// it has no reference any more. A probe the member asked answered that it
// does not lead is not noted: that member is no reference.
func (f *memberForward) noteMemberClock(leader uint64, sample memberClockSample) {
	previous := f.clock.Load()
	next := previous.next(leader, sample, f.wallNow().UTC())
	f.clock.Store(next)
	f.logMemberClockEdge(previous, next)
}

// forgetMemberClock drops the verdict when this member leads: it is the
// reference now.
func (f *memberForward) forgetMemberClock() {
	if previous := f.clock.Swap(nil); previous != nil {
		f.logMemberClockEdge(previous, nil)
	}
}

// logMemberClockEdge writes one line when the level changes, not one per
// sample.
func (f *memberForward) logMemberClockEdge(previous, next *memberClock) {
	if f.log == nil {
		return
	}
	before, after := "", ""
	if previous != nil {
		before = previous.level
	}
	if next != nil {
		after = next.level
	}
	// Between no verdict and ok there is nothing to report.
	quiet := func(level string) bool { return level == "" || level == memberClockOK }
	if before == after || (quiet(before) && quiet(after)) {
		return
	}
	switch {
	case after == "" && next != nil && previous != nil && next.leader == previous.leader:
		// The same reference, but the last probes took no new median (too
		// few samples, or none): the skew cannot be judged, so it does not
		// refuse business.
		f.log.Warn("this member's clock offset from the database leader can no longer be measured; it forgets its verdict and serves until it is measured again",
			"leader", next.leader, "this_member", f.memberID(), "previous_state", before,
			"previous_offset_ms", previous.offset.Milliseconds(), "probes_without_median", next.unjudged,
			"probes_without_sample", unmeasuredRun(next.probes))
	case after == memberClockClosed:
		f.log.Error("this member's clock differs from the database leader's beyond the limit; it is not ready and refuses business until the clock is corrected",
			"leader", next.leader, "this_member", f.memberID(), "offset_ms", next.offset.Milliseconds(),
			"uncertainty_ms", next.uncertainty.Milliseconds(), "limit_ms", memberClockCloseAfter.Milliseconds())
	case after == memberClockWarn:
		f.log.Warn("this member's clock differs from the database leader's; correct its time synchronization",
			"leader", next.leader, "this_member", f.memberID(), "offset_ms", next.offset.Milliseconds(),
			"uncertainty_ms", next.uncertainty.Milliseconds(), "warn_ms", memberClockWarnAfter.Milliseconds())
	case after == memberClockOK:
		f.log.Info("this member's clock agrees with the database leader's again", "leader", next.leader,
			"this_member", f.memberID(), "offset_ms", next.offset.Milliseconds())
	default:
		// No verdict any more: a new reference, or this member leads.
		f.log.Info("this member's clock verdict starts again against a new reference", "this_member", f.memberID())
	}
}

// refuseClockSkew answers a request on the public listener at once while this
// member's clock verdict is closed: readiness and business both get 503
// CLUSTER_CLOCK_SKEW. The leader never refuses for its own clock. Without a
// known leader the verdict stands: no probe runs to age it.
func (f *memberForward) refuseClockSkew(w http.ResponseWriter, r *http.Request) bool {
	clock := f.closedClock()
	if clock == nil {
		return false
	}
	// A state an operator has to end: not hidden behind a reopening.
	f.hold.endReopening("operator_state", refusalClockSkew)
	f.refusals.mark(w, r, refusalClockSkew)
	// The state passes once the clock is corrected; an agent comes back
	// after the Retry-After, through the entry, to another member.
	// A refusal: code, params, header and Retry-After as before, in the
	// refusal's one shape (ADR 0147 decision 3 A). Close the connection so
	// keep-alive clients behind a TCP entry reconnect to a ready member.
	w.Header().Set("Connection", "close")
	messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterClockSkew, proto.ConnectRetryAfterSeconds*time.Second,
		map[string]any{"offset_ms": clock.offset.Milliseconds(), "limit_ms": memberClockCloseAfter.Milliseconds()},
		"this member's clock differs from the cluster leader's beyond the limit; the request was not processed").Because(w.Header().Get(businessRefusalHeader)))
	return true
}

// closedClock is the clock verdict this member, not leading, refuses for;
// nil while it does not.
func (f *memberForward) closedClock() *memberClock {
	if !f.routed() {
		return nil
	}
	if leader, known := f.observedLeader(); known && leader == f.memberID() {
		return nil
	}
	if clock := f.clock.current(); clock.closed() {
		return clock
	}
	return nil
}

// clockAnswer is the clock offset the member health answers carry: nil on
// the leader and until this member is judged.
func (f *memberForward) clockAnswer() *dto.MemberClockOffset {
	if f == nil {
		return nil
	}
	if leader, known := f.observedLeader(); known && leader == f.memberID() {
		return nil
	}
	clock := f.clock.current()
	if clock == nil || clock.level == "" {
		return nil
	}
	return &dto.MemberClockOffset{
		OffsetMS:      clock.offset.Milliseconds(),
		UncertaintyMS: clock.uncertainty.Milliseconds(),
		Leader:        clock.leader,
		State:         clock.level,
		MeasuredAt:    clock.measuredAt,
	}
}

// leaderNow returns this member's best estimate of the leader's UTC wall clock
// for evaluating replicated credential lifetimes on local routes such as
// authenticated /api/v1/healthz. The leader is the reference and always uses
// its own wall clock; a follower with a standing verdict against its leader
// adjusts its wall clock by the measured offset with a monotonic probe floor.
func (f *memberForward) leaderNow() time.Time {
	if f == nil {
		return time.Now().UTC()
	}
	wall := f.wallNow()
	if leader, known := f.observedLeader(); known {
		if leader == f.memberID() {
			return wall.UTC()
		}
		clock := f.clock.current()
		if clock == nil || clock.level == "" || clock.leader != leader {
			return wall.UTC()
		}
		return clock.leaderTime(wall, time.Now())
	}
	// No fresh leader observation right now (e.g. brief election): keep using
	// the standing verdict for a remote leader, consistent with clockAnswer.
	clock := f.clock.current()
	if clock == nil || clock.level == "" || clock.leader == f.memberID() {
		return wall.UTC()
	}
	return clock.leaderTime(wall, time.Now())
}

// clusterClock returns this member's best estimate of the leader's UTC wall
// clock, whether a business generation is active or not.
func (r *memberRuntime) clusterClock() time.Time {
	if r == nil {
		return time.Now().UTC()
	}
	if r.forward != nil {
		return r.forward.leaderNow()
	}
	if r.route != nil {
		if f := r.route.current.Load(); f != nil {
			return f.leaderNow()
		}
	}
	return r.clock.current().leaderTime(time.Now(), time.Now())
}
