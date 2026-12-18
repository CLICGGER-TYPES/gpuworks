//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// memberReadiness is what a member's readyz answers from beyond its proof
// (ADR 0109 decision 14): its own database node's account of its leader and
// the business read made in the background. Answering reads both from
// memory and does no I/O.
type memberReadiness struct {
	// node is what this member's database node says about its leader.
	node func() cluster.NodeLeader
	// hold is how long the node may know no leader before readyz answers
	// 503: max(the tier's election timeout, 2 s).
	hold time.Duration
	// reads is the generation's background business read.
	reads *businessReadsProbe
	now   func() time.Time
	log   *slog.Logger
	// lost is the node verdict readyz answered last, so a change is logged
	// once.
	lost atomic.Bool
	// running says the business reads run; until they do readyz reads
	// for itself, as a server that is no member does.
	running atomic.Bool
}

// newMemberReadiness is the readiness of a member on st, at this process's
// storage tier.
func newMemberReadiness(st *store.Store, log *slog.Logger) *memberReadiness {
	tier := cluster.ProcessStorageTier()
	return &memberReadiness{
		node:  st.DatabaseNodeLeader,
		hold:  cluster.NodeLeaderHold(tier),
		reads: newBusinessReadsProbe(st.CheckBusinessReads, materialProofTimingFor(tier).readBound()),
		now:   time.Now,
		log:   log,
	}
}

// begin marks the business reads as running, before run starts them, so
// that no readyz in between reads for itself; false when there are none.
func (m *memberReadiness) begin() bool {
	if m == nil || m.reads == nil {
		return false
	}
	m.running.Store(true)
	return true
}

// run makes the business reads until ctx ends, after begin. The member's
// route runs it for as long as it serves, beside its leader observation.
func (m *memberReadiness) run(ctx context.Context) {
	defer m.running.Store(false)
	m.reads.run(ctx)
}

// serveReadiness answers readyz on a member: 503 no_known_leader while its
// database node has lost the majority or known no leader for longer than
// the hold, then the route and clock verdicts, then the background business
// read. next answers a member that has no readiness of its own.
func (f *memberForward) serveReadiness(w http.ResponseWriter, r *http.Request, next http.Handler) {
	m := f.readiness
	if m.refuseWithoutNodeLeader(w, r, f.refusals) || f.refuseUnreachableLeader(w, r) || f.refuseClockSkew(w, r) {
		return
	}
	if m == nil || m.reads == nil {
		next.ServeHTTP(w, r)
		return
	}
	switch m.readsVerdict() {
	case businessReadsLate:
		f.refusals.refuse(w, r, refusalRequestDeadline)
	case businessReadsFailed:
		api.WriteReadiness(w, false)
	default:
		api.WriteReadiness(w, true)
	}
}

// readsVerdict is the background reader's verdict as readyz reads it. A
// reader that is not running, one not yet started or one whose context has
// ended, is failed whatever its last verdict: readyz never reads for itself
// on a member, so it cannot wait past S.
func (m *memberReadiness) readsVerdict() businessReadsVerdict {
	if !m.running.Load() {
		return businessReadsFailed
	}
	return m.reads.state()
}

// readinessVerdict returns whether this member's forward path and background
// business read are ready, and the refusal code when not ready. Both readyz
// and GET /api/v1/entry-proof use this verdict (ADR 0153 decision 4).
func (f *memberForward) readinessVerdict() (bool, string) {
	if f == nil {
		return true, ""
	}
	if f.readiness.nodeLost() {
		return false, refusalNoKnownLeader
	}
	if leader, known := f.observedLeader(); known && leader != f.memberID() {
		if f.leaderUnreachable(leader) {
			return false, refusalLeaderUnreachable
		}
		if f.closedClock() != nil {
			return false, refusalClockSkew
		}
	}
	if f.readiness == nil || f.readiness.reads == nil {
		return true, ""
	}
	switch f.readiness.readsVerdict() {
	case businessReadsLate:
		return false, refusalRequestDeadline
	case businessReadsFailed:
		return false, refusalBusinessReadsUnavailable
	default:
		return true, ""
	}
}

// readsReady reports whether the member's answers may say ready on the
// background read: true where the member has no reader, as readyz answers
// without one (GWKS-674, ADR 0109 decision 3).
func (f *memberForward) readsReady() bool {
	if f == nil || f.readiness == nil || f.readiness.reads == nil {
		return true
	}
	return f.readiness.readsVerdict() == businessReadsReady
}

// readinessNodeLost is nodeLost of the forward's readiness; a nil forward
// has none.
func (f *memberForward) readinessNodeLost() bool {
	return f != nil && f.readiness.nodeLost()
}

// nodeLost reports whether readyz answers no_known_leader now for this
// member's database node; the member's own answers read it too, so they do
// not say ready while readyz refuses (GWKS-674). Nil has no verdict.
func (m *memberReadiness) nodeLost() bool {
	if m == nil || m.node == nil {
		return false
	}
	return m.node().Lost(m.now(), m.hold)
}

func (m *memberReadiness) refuseWithoutNodeLeader(w http.ResponseWriter, r *http.Request, refusals *businessRefusals) bool {
	if m == nil || m.node == nil {
		return false
	}
	now := m.now()
	node := m.node()
	lost := node.Lost(now, m.hold)
	if m.lost.Swap(lost) != lost && m.log != nil {
		if lost {
			m.log.Warn("this member's database node knows no leader; readyz answers no_known_leader",
				"no_majority_contact", node.NoMajority, "without_leader_ms", now.Sub(node.Since).Milliseconds(), "hold_ms", m.hold.Milliseconds())
		} else {
			m.log.Info("this member's database node knows a leader again; readyz no longer answers no_known_leader")
		}
	}
	if !lost {
		return false
	}
	refusals.refuse(w, r, refusalNoKnownLeader)
	return true
}
