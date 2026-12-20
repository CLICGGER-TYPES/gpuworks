//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// memberServiceHandler is the health and admission entry in front of the
// ordinary API router. Public GET /healthz stays the process liveness payload.
// Authenticated GET /api/v1/healthz keeps its token check; the router adds the
// member's answers (memberHealthAnswers). Both are answered whether or not
// business is ready. Any other route is admitted when the member is
// business-ready, including a healthy follower that is not the scheduler.
func memberServiceHandler(next http.Handler, member *App, refusals *businessRefusals) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if next == nil {
			refusals.refuse(w, r, refusalNoHandler)
			return
		}
		if r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/api/v1/healthz") {
			next.ServeHTTP(w, r)
			return
		}
		if member.heldInProofGrace() {
			// The closed member is in its proof-expiry grace window: the
			// member route refuses as the gate in front of the public
			// listener does, so a forwarded request or a relayed agent
			// is not admitted on a proof that ran out.
			refusals.refuse(w, r, refusalProofExpired)
			return
		}
		if service := member.memberService(r.Context(), false); !service.BusinessReady {
			reason := service.BusinessRefusal
			if code := member.proofRefusedAs(); code != "" && reason == refusalProofNotEligible {
				// The same code the gate in front gives for this state.
				reason = code
			}
			if reason == refusalDataSuperseded {
				refusals.mark(w, r, reason)
				member.materialEligibilityMu.Lock()
				eligibility := member.materialEligibility
				member.materialEligibilityMu.Unlock()
				if answerSuperseded(w, reason, eligibility) {
					return
				}
				answerNotReady(w)
				return
			}
			refusals.refuse(w, r, reason)
			return
		}
		next.ServeHTTP(w, withAdmittedRefusalEpoch(r, refusals))
	})
}

// healthSchedulingWait bounds the fallback LocalSchedulingLeader probe when a
// store does not expose an in-memory local database leadership view.
var healthSchedulingWait = 250 * time.Millisecond

// memberService reads the facts this process already has. Scheduling leadership
// is consulted only when the caller is presenting that answer, preferring the
// zero-I/O local database leadership view so a partitioned or minority member
// never blocks /api/v1/healthz waiting on a quorum RPC (GWKS-963). Business
// admission does not need it, so a follower can serve without a leader query.
func (a *App) memberService(ctx context.Context, scheduling bool) MemberService {
	if a == nil || a.store == nil {
		return EvaluateMemberService(false, false, false, false, false)
	}
	leader := false
	if scheduling {
		if local := a.store.DatabaseLocalLeadership(); local.Known {
			leader = local.Leading
		} else {
			leaderCtx, cancel := context.WithTimeout(ctx, healthSchedulingWait)
			defer cancel()
			if ok, err := a.store.LocalSchedulingLeader(leaderCtx); err == nil {
				leader = ok
			}
		}
	}
	return EvaluateMemberService(true, a.materialsSurviveFault(), leader, a.sessionsRoutable(), a.targetsCurrent())
}

// materialsSurviveFault is true until this process installs a material proof
// or single-member trust-root closure state. An installed proof counts only
// while it is still eligible; a single-member runtime counts while not closed
// by a trust-root verdict (GWKS-1160).
func (a *App) materialsSurviveFault() bool {
	if a == nil {
		return false
	}
	a.materialEligibilityMu.Lock()
	eligibility := a.materialEligibility
	a.materialEligibilityMu.Unlock()
	if eligibility != nil {
		return eligibility.Eligible()
	}
	if a.singleMemberTrust != nil {
		return a.singleMemberTrust.open()
	}
	return true
}

// proofRefusedAs is the refusal code of the database's refusal this member's
// last proof ended on, or empty.
func (a *App) proofRefusedAs() string {
	if a == nil {
		return ""
	}
	a.materialEligibilityMu.Lock()
	eligibility := a.materialEligibility
	a.materialEligibilityMu.Unlock()
	return eligibility.refusedAs()
}

// sessionsRoutable is true when this process serves its own sessions. A noted
// membership with no listen address cannot accept session calls.
func (a *App) sessionsRoutable() bool {
	if a == nil || a.store == nil {
		return false
	}
	route, ok := a.store.ClusterSessionRoute()
	if !ok {
		return true
	}
	return strings.TrimSpace(route.Listen) != ""
}

// targetsCurrent is the member-level input. Each resource already carries its
// own target version; this process does not keep a second generation that
// would mark every target stale together.
func (a *App) targetsCurrent() bool { return true }

// memberHealthAnswers is what the API router's /api/v1/healthz adds on a
// cluster member: the member's answers and refusal counts, read from their
// values on each request. nil on an App with no member runtime.
func (a *App) memberHealthAnswers() func(context.Context) dto.MemberAnswers {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok {
		return nil
	}
	return func(ctx context.Context) dto.MemberAnswers {
		nodeLost := runtime.forward.readinessNodeLost()
		service := a.memberService(ctx, !nodeLost)
		// The member does not say it is ready while its readiness says it
		// is not (GWKS-674): readiness refuses for the forward path, inside
		// the proof's readiness margin, while its database node has lost the
		// majority, and while its background business read is not ready
		// (ADR 0109 decisions 3, 10 and 14).
		ready := service.BusinessReady && !a.heldInProofGrace() && runtime.forward.businessRefusal() == "" && runtime.gate.proofReady() && !nodeLost && runtime.forward.readsReady()
		answers := dto.MemberAnswers{
			Live:           service.Live,
			BusinessReady:  ready,
			Schedulable:    service.Schedulable,
			EntryCandidate: a.entryCandidate(ctx, ready),
		}
		if refused := runtime.refusals.snapshot(); len(refused) != 0 {
			answers.BusinessRefusals = refused
		}
		if expires := runtime.certificateExpiresAt(); !expires.IsZero() {
			expires = expires.UTC()
			answers.CertificateExpiresAt = &expires
		}
		answers.ClockOffset = runtime.forward.clockAnswer()
		if runtime.clusterMember() {
			if stalls := memberStorageStalls(a.cfg.DataDir); stalls != nil {
				converted := dto.MemberStorageStalls(*stalls)
				answers.StorageStalls = &converted
			}
		}
		answers.StorageHeadroom = runtime.storageHeadroomAnswer(a)
		answers.MaterialDigests = a.materialDigestsAnswer()
		answers.MaterialReplicas = a.materialReplicasAnswer()
		answers.ProofRenewals = a.proofRenewalsAnswer()
		answers.Materials = a.memberMaterialsAnswer(time.Now())
		answers.CatalogReplay = a.catalogReplay.snapshot()
		return answers
	}
}

// memberClusterClock returns this member's best estimate of the leader's UTC
// wall clock (member_clock_skew.go), used to evaluate replicated credential
// lifetimes on local routes such as authenticated /api/v1/healthz. Nil on an
// App with no member runtime.
func (a *App) memberClusterClock() func() time.Time {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok {
		return nil
	}
	return runtime.clusterClock
}

type capturingResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *capturingResponse) Header() http.Header {
	if c.header == nil {
		c.header = make(http.Header)
	}
	return c.header
}

func (c *capturingResponse) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *capturingResponse) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

func (c *capturingResponse) replay(w http.ResponseWriter) {
	copyHeader(w.Header(), c.Header())
	status := c.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(c.body.Bytes())
}

func copyHeader(dst, src http.Header) {
	for key, values := range src {
		copied := make([]string, len(values))
		copy(copied, values)
		dst[key] = copied
	}
}
