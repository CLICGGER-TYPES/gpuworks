//go:build linux && dqlite

package app

import (
	"context"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/api"
)

// businessHandlerGate keeps a closed member's HTTP handler stable while its
// business handler is installed or withdrawn. It starts closed; a later stage
// must enforce candidate admission before installation and per request.
type businessHandlerGate struct {
	mu                  sync.Mutex
	active              *businessHandler
	materialRequired    atomic.Bool
	materialEligibility atomic.Pointer[materials.Eligibility]
	readinessLog        *slog.Logger
	// refusals is the member's record of what it refused; nil counts nothing.
	refusals *businessRefusals
	// clusterUpgrade is set while this member's business is closed for a
	// cluster upgrade; the closed answer then says so. hold answers some
	// refusals as the upgrade outside that (cluster_upgrade_hold.go).
	clusterUpgrade atomic.Bool
	hold           *clusterUpgradeHold
	// upgradeProgress answers the public progress document of a cluster
	// upgrade in either state; nil for a gate without a database session.
	upgradeProgress *clusterUpgradeProgress
	// grace is the closed member's proof-expiry grace window; nil has none.
	grace *proofGrace
	// route is the member route of the generation serving now; nil without
	// one. Business it refuses on the forward path is not open.
	route *memberRoute
	// entryProof answers GET /api/v1/entry-proof locally even while business
	// is closed (ADR 0153 decision 4).
	entryProof http.Handler
}

type businessHandler struct {
	http.Handler
	inFlight int
	retired  bool
	drained  chan struct{}
}

// businessHandlerDrain retains the old generation's completion signal across
// bounded waits, so a timed-out caller can finish cleanup after it drains.
type businessHandlerDrain struct {
	done <-chan struct{}
}

func newBusinessHandlerGate(loggers ...*slog.Logger) *businessHandlerGate {
	gate := &businessHandlerGate{}
	var log *slog.Logger
	if len(loggers) != 0 {
		log = loggers[0]
	}
	gate.readinessLog = log
	return gate
}

// refuse answers as a closed member and names the reason: the gate's own
// reason, as its readiness log line has it, as its refusal code.
func (g *businessHandlerGate) refuse(w http.ResponseWriter, r *http.Request, reason string) {
	g.serveClosed(w, r, refusalCodeOf(reason))
}

// serveClosed is the gate's answer while business is closed; reason is the
// refusal code a business request is refused with.
func (g *businessHandlerGate) serveClosed(w http.ResponseWriter, r *http.Request, reason string) {
	w.Header().Set("Cache-Control", "no-store")
	if livenessProbe(r) {
		// Liveness holds in every state; a closed member says what its
		// build says and counts nothing, having no business to count with.
		api.WriteLiveness(w)
		return
	}
	if g.clusterUpgrade.Load() || g.hold.answersAsUpgrade(reason) {
		answerClusterUpgrade(w, r, g.refusals)
		return
	}
	g.refusals.mark(w, r, reason)
	if answerSuperseded(w, reason, g.materialEligibility.Load()) {
		return
	}
	answerNotReady(w)
}

// livenessProbe is the public GET /healthz. It answers 200 in either state:
// an open member's business service answers it, as a single server does, and
// a closed member's gate answers it from the build.
func livenessProbe(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == "/healthz"
}

func (g *businessHandlerGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g.entryProof != nil && r.Method == http.MethodGet && r.URL.Path == accessaddress.EntryProofPath {
		g.entryProof.ServeHTTP(w, r)
		return
	}
	if g.upgradeProgress != nil && r.URL.Path == ClusterUpgradeProgressPath {
		g.upgradeProgress.serve(w, r, g.businessOpen())
		return
	}
	if g.materialRequired.Load() {
		ready, reason, _ := g.admission(0)
		if !ready && r.URL.Path != "/api/v1/readyz" && r.URL.Path != "/api/v1/healthz" && !livenessProbe(r) {
			// Probes report the current state immediately; business requests
			// may wait out a transient closure.
			g.awaitTransientReopen(r.Context(), businessTransientReopenWait)
			ready, reason, _ = g.admission(0)
		}
		if !ready {
			g.refuse(w, r, reason)
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/readyz" {
				g.logReadinessRejection(r, "entry", reason, time.Time{}, 0, 0)
			}
			return
		}
	}
	g.mu.Lock()
	active := g.active
	if active != nil {
		active.inFlight++
	}
	g.mu.Unlock()
	if active != nil {
		defer g.leave(active)
		active.ServeHTTP(w, r)
		return
	}
	g.refuse(w, r, refusalNoGeneration)
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/readyz" {
		g.logReadinessRejection(r, "entry", "no_business_generation", time.Time{}, 0, 0)
	}
}

// readinessVerdict returns the member's current readiness and refusal code
// without performing I/O or waiting, shared by readyz and GET /api/v1/entry-proof
// (ADR 0153 decision 4).
func (g *businessHandlerGate) readinessVerdict() (bool, string) {
	if g == nil {
		return true, ""
	}
	if g.clusterUpgrade.Load() {
		return false, refusalClusterUpgrade
	}
	if g.materialRequired.Load() {
		if ready, reason, _ := g.readiness(g.materialEligibility.Load()); !ready {
			code := refusalCodeOf(reason)
			if g.hold.answersAsUpgrade(code) {
				return false, refusalClusterUpgrade
			}
			return false, code
		}
	}
	g.mu.Lock()
	active := g.active != nil && !g.active.retired
	g.mu.Unlock()
	if !active {
		code := refusalNoGeneration
		if g.hold.answersAsUpgrade(code) {
			return false, refusalClusterUpgrade
		}
		return false, code
	}
	if g.route != nil {
		if forward := g.route.current.Load(); forward != nil {
			if ready, refusal := forward.readinessVerdict(); !ready {
				if g.hold.answersAsUpgrade(refusal) {
					return false, refusalClusterUpgrade
				}
				return false, refusal
			}
		}
	}
	return true, ""
}

// businessOpen reports whether a request arriving now would reach the
// business handler: admitted by the gate, and not refused on the forward
// path of the generation serving now (GWKS-674).
func (g *businessHandlerGate) businessOpen() bool {
	if g.materialRequired.Load() {
		if ready, _, _ := g.admission(0); !ready {
			return false
		}
	}
	if g.route != nil && g.route.current.Load().businessRefusal() != "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active != nil
}

func (g *businessHandlerGate) requireMaterialEligibility() {
	g.materialRequired.Store(true)
}

func (g *businessHandlerGate) setMaterialEligibility(eligibility *materials.Eligibility) {
	g.materialEligibility.Store(eligibility)
}

// setBusinessHandler installs a handler for later requests; nil withdraws it.
// Requests that already entered a handler finish through that handler.
//
// A request is admitted on what this process already holds: the current
// generation and the member's last confirmed proof, which a background worker
// renews and which ends on a refusal or when it cannot be renewed inside its
// window. No request waits for a replicated write to be admitted, so a
// storage stall shorter than that window delays no request and refuses none.
func (g *businessHandlerGate) setBusinessHandler(handler http.Handler) {
	g.installBusinessHandler(handler)
	if handler != nil {
		// Business may be open now: a reopening after a cluster upgrade
		// ends here, not at the next request.
		g.noteOpen()
	}
}

func (g *businessHandlerGate) installBusinessHandler(handler http.Handler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.retire(g.active)
	if handler == nil {
		g.active = nil
	} else {
		active := &businessHandler{drained: make(chan struct{})}
		business := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			readiness := r.Method == http.MethodGet && r.URL.Path == "/api/v1/readyz"
			var started time.Time
			if readiness {
				started = time.Now()
			}
			// A withdrawal or an invalidation can land between the gate's
			// entry check and this handler. Recheck both before business.
			g.mu.Lock()
			current := g.active == active && !active.retired
			g.mu.Unlock()
			materialReady, reason := true, "generation_changed"
			if current && g.materialRequired.Load() {
				materialReady, reason, _ = g.admission(0)
			}
			if !current || !materialReady {
				g.refuse(w, r, reason)
				if readiness {
					g.logReadinessRejection(r, "post_admission", reason, started, 0, 0)
				}
				return
			}
			if readiness {
				g.serveReadiness(w, r, active, handler, started)
				return
			}
			handler.ServeHTTP(w, withAdmittedRefusalEpoch(r, g.refusals))
		})
		active.Handler = business
		g.active = active
	}
}

// noteOpen ends a reopening after a cluster upgrade once business really
// opens (clusterUpgradeHold.reconsider). It may run under a generation's
// phaseMu (activation installs the handler there), so it only reads:
// openUnrecorded never latches an expiry or runs a close.
func (g *businessHandlerGate) noteOpen() {
	g.hold.reconsider("business_open")
}

// openUnrecorded is businessOpen for the upgrade hold: the same question
// without its side effects. businessOpen asks the proof as admission does,
// which records an expiry it finds and runs the close, and the close takes
// the generation's phaseMu; the hold asks from activation (under phaseMu),
// from the proof worker and from the forwarder's loops, none of which may
// run a close. An expiry not yet recorded reads as closed here.
func (g *businessHandlerGate) openUnrecorded() bool {
	if g.materialRequired.Load() && (!g.materialEligibility.Load().AdmitsUnrecorded() || g.grace.Active()) {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active != nil
}

// upgradeHold is the hold the gate answers by; nil on a gate without one.
func (g *businessHandlerGate) upgradeHold() *clusterUpgradeHold {
	if g == nil {
		return nil
	}
	return g.hold
}

func (g *businessHandlerGate) logReadinessRejection(r *http.Request, stage, reason string, started time.Time, remaining, required time.Duration) {
	if g.readinessLog == nil {
		return
	}
	attrs := []any{"stage", stage, "reason", reason}
	if !started.IsZero() {
		attrs = append(attrs, "elapsed_ms", float64(min(max(time.Since(started), 0), time.Minute))/float64(time.Millisecond))
	}
	if required > 0 {
		window := g.materialEligibility.Load().ProofWindow()
		attrs = append(attrs, "remaining_ms", float64(min(max(remaining, 0), window))/float64(time.Millisecond), "required_ms", float64(required)/float64(time.Millisecond))
	}
	// No outer trusted request-ID source exists before the staged API pipeline.
	// Caller headers and low-level errors never cross this diagnostic boundary.
	g.readinessLog.DebugContext(r.Context(), "business readiness rejected", attrs...)
}

// admission is what every check of the gate reads: the member's material
// proof and, on a closed member, its proof-expiry grace window. The window
// refuses with proof_expired whatever the proof says until it ends, so that
// admission reopens together with business writes (closed_business_grace.go).
// The proof is read first either way: its request-path check latches an
// expiry and runs the close that may end the window.
func (g *businessHandlerGate) admission(minRemaining time.Duration) (bool, string, time.Duration) {
	ready, reason, remaining := g.materialEligibility.Load().EligibleForResult(minRemaining)
	if g.grace.Active() {
		return false, refusalProofExpired, 0
	}
	return ready, reason, remaining
}

// withdrawBusinessHandler closes admission and waits only for the generation
// it withdrew. It returns the drain handle even on timeout, allowing a later
// bounded wait before releasing that generation's resources.
func (g *businessHandlerGate) withdrawBusinessHandler(ctx context.Context) (*businessHandlerDrain, error) {
	g.mu.Lock()
	old := g.active
	g.active = nil
	g.retire(old)
	g.mu.Unlock()
	if old == nil {
		return nil, nil
	}
	drain := &businessHandlerDrain{done: old.drained}
	return drain, drain.wait(ctx)
}

func (d *businessHandlerDrain) wait(ctx context.Context) error {
	select {
	case <-d.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retire is called with g.mu held.
func (g *businessHandlerGate) retire(handler *businessHandler) {
	if handler == nil || handler.retired {
		return
	}
	handler.retired = true
	if handler.inFlight == 0 {
		close(handler.drained)
	}
}

func (g *businessHandlerGate) leave(handler *businessHandler) {
	g.mu.Lock()
	handler.inFlight--
	if handler.retired && handler.inFlight == 0 {
		close(handler.drained)
	}
	g.mu.Unlock()
}
