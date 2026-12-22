//go:build linux && dqlite

package app

import (
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials"
)

// serveReadiness answers GET /api/v1/readyz on an installed business
// generation. It answers from the member's current state and never waits:
// not for a renewal in flight, not for a proof, not for a database read. A
// member whose proof has less than its tier's readiness margin left is about
// to stop admitting and says so at once; one whose proof has expired was
// already refused at the gate's entry.
//
// On a member the handler behind answers the rest from memory as well (ADR
// 0109 decision 14): the member's database node's account of its leader, the
// route and clock verdicts, and the business read made in the background
// (member_readiness_dqlite.go). A handler that has no background read yet
// reads for itself, as a server that is no member does; its answer is
// buffered and published only while the generation and the proof it stood on
// still stand, so a read that outlives either never says ready.
//
// The rule is the proof's readyAt on the current result, so a member state
// snapshot carrying the proof's validity can answer the same without this
// gate.
func (g *businessHandlerGate) serveReadiness(w http.ResponseWriter, r *http.Request, active *businessHandler, handler http.Handler, started time.Time) {
	eligibility := g.materialEligibility.Load()
	if g.materialRequired.Load() {
		if ready, reason, remaining := g.readiness(eligibility); !ready {
			g.refuse(w, r, reason)
			g.logReadinessRejection(r, "margin", reason, started, remaining, eligibility.ReadinessMargin())
			return
		}
	}
	response := &capturingResponse{}
	handler.ServeHTTP(response, r)
	if stands, reason, remaining := g.readinessStands(active, eligibility); !stands {
		g.refuse(w, r, reason)
		g.logReadinessRejection(r, "publish", reason, started, remaining, eligibility.ReadinessMargin())
		return
	}
	response.replay(w)
}

// readinessStands reports whether the generation and the proof a readiness
// answer was made on still stand: the same generation answers, the same
// proof worker keeps it, and the proof still has its margin left.
func (g *businessHandlerGate) readinessStands(active *businessHandler, eligibility *materials.Eligibility) (bool, string, time.Duration) {
	g.mu.Lock()
	current := g.active == active && !active.retired
	g.mu.Unlock()
	if !current {
		return false, refusalGenerationChanged, 0
	}
	if !g.materialRequired.Load() {
		return true, "", 0
	}
	if g.materialEligibility.Load() != eligibility {
		return false, refusalGenerationChanged, 0
	}
	return g.readiness(eligibility)
}

// proofReady is the readiness rule on the member's proof as readyz applies
// it before its business read, without the read: the proof is valid with
// at least the readiness margin left, and no grace window holds. A gate that
// requires no proof, and nil, have no rule.
func (g *businessHandlerGate) proofReady() bool {
	if g == nil || !g.materialRequired.Load() {
		return true
	}
	ready, _, _ := g.readiness(g.materialEligibility.Load())
	return ready
}

// readiness is the readiness rule as the gate reads it: the proof's readiness
// on the current result, refused with proof_expired while the closed member's
// proof-expiry grace window holds, as admission is.
func (g *businessHandlerGate) readiness(eligibility *materials.Eligibility) (bool, string, time.Duration) {
	ready, reason, remaining := eligibility.Readiness()
	if g.grace.Active() {
		return false, refusalProofExpired, 0
	}
	return ready, reason, remaining
}
