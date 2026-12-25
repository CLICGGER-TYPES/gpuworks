package app

import (
	"context"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/controller"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/leaderterm"
	"gpuworks.ai/gpuworks/internal/server/provider"
)

// haRuntime is what membership of a replicated control plane adds to one
// server's lifecycle. A single-node server has none: every call site below
// then does exactly what it did before there were members.
//
// A member is in one of two states. While its business is closed it has no
// business store: New returns an App that only carries the runtime, and
// runClosed serves it. Once business is open the App is assembled as on a
// single node and the runtime takes part at the remaining hook points.
type haRuntime interface {
	// runClosed serves a member whose business is closed until ctx ends or
	// serving fails. It reports false, without doing anything, for a member
	// whose business is open: Run then serves business.
	runClosed(ctx context.Context, a *App) (handled bool, err error)
	// generation reports a business App that is one generation of a closed
	// member rather than a server of its own: it borrows the member's store
	// and listeners, so assembly leaves the stored state as the cluster has
	// it and Close leaves the store open.
	generation() bool
	// clusterMember reports a member of a cluster: a generation, or a
	// server with enrollment material. A server of the cluster build that
	// was never initialized as a cluster is a single server and reports
	// false. Initialization runs on a stopped server, so the answer holds
	// for the App's life.
	clusterMember() bool
	// assemble adds the member's part to a business App being assembled, once
	// its token signer and catalog package store exist: it checks the store
	// against the member's enrollment and prepares the enrollment endpoint.
	assemble(a *App, signer *auth.TokenSigner, catalog *packages.Store) error
	// handler puts the member's business admission in front of the business
	// handler. A closed or ineligible member answers 503 there.
	handler(next http.Handler) http.Handler
	// start brings up what a serving member runs beside business, after the
	// business listeners are bound and before any business loop: the
	// enrollment listener, transport authorization and material replication.
	// A later failure that must end Run is sent on failed. stop is called
	// once, after Run has drained business.
	start(ctx context.Context, a *App, failed chan<- error) (stop func(), err error)
	// runLeaderTerm runs run once per leadership term: only while this
	// member is the local scheduling leader, each term on a fresh context
	// that ends, and is waited for, when the term does; until ctx ends.
	runLeaderTerm(ctx context.Context, a *App, run func(context.Context))
	// beforeClose withdraws what still uses the store. While it fails the
	// App keeps its store and its runtime lease, and Close reports the error.
	beforeClose(a *App) error
	// afterClose releases what outlives the store, such as a member's Raft
	// session.
	afterClose(a *App) error
}

// memberHandler is the business handler behind the member's admission.
func (a *App) memberHandler(next http.Handler) http.Handler {
	if a.ha == nil {
		return next
	}
	return a.ha.handler(next)
}

// runClosedMember serves a member whose business is closed.
func (a *App) runClosedMember(ctx context.Context) (bool, error) {
	if a.ha == nil {
		return false, nil
	}
	return a.ha.runClosed(ctx, a)
}

// startMember starts the member's own listeners and control loops.
func (a *App) startMember(ctx context.Context, failed chan<- error) (func(), error) {
	if a.ha == nil {
		return func() {}, nil
	}
	stop, err := a.ha.start(ctx, a, failed)
	if err != nil {
		return nil, err
	}
	if stop == nil {
		stop = func() {}
	}
	return stop, nil
}

// runLeaderTerm runs the leader-only workers (businessWorkerPlan): the
// controller, the Agent upgrade loop and every other loop whose actions must
// happen once for the cluster. Among members only the local scheduling leader
// runs them, all in the one run each leadership term is given, sharing its
// leader observation (ADR 0090 decision 10, ADR 0109 decision 2). A term that
// ends is cancelled and waited for before the next one starts; each term
// starts its workers again, on fresh state.
func (a *App) runLeaderTerm(ctx context.Context, workers []leaderterm.Worker) {
	run := func(ctx context.Context) {
		if a.hub != nil {
			a.hub.NoteObservationStart()
		}
		a.terms.RunTerm(ctx, workers, a.termTrace)
	}
	if a.ha == nil {
		run(ctx)
		return
	}
	a.ha.runLeaderTerm(ctx, a, run)
}

// clusterDrainProbe wraps probe with the term idle window on a control-plane
// cluster member so a new leader does not treat zero gateway in-flight work
// as idle while streams from the previous leader may still run on its retired
// data lane (ADR 0096, ADR 0109 decision 2). A single server leaves probe as
// it is.
func clusterDrainProbe(probe controller.DrainProbe, ha haRuntime) controller.DrainProbe {
	if ha == nil || !ha.clusterMember() {
		return probe
	}
	return controller.WithTermDrainIdleWindow(probe, controller.DefaultTermDrainIdleWindow)
}

// leaderTermSince reports when this control-plane cluster member's current
// leadership term began for memory-only reads (ADR 0120 decision 8). On a
// single server it returns nil so responses omit the term-start fields.
func (a *App) leaderTermSince() func() time.Time {
	if a.ha == nil || !a.ha.clusterMember() {
		return nil
	}
	return a.terms.StartedAt
}

// setupLegacyProviderHostKeys validates any legacy member-local provider
// host-key file on this App's own provider service (without mutating global
// driver prototypes) and wires one-time import into the replicated database on
// single-server startup and inside the leader-term start-steps worker
// (ADR 0120 decision 9, GWKS-832).
func (a *App) setupLegacyProviderHostKeys(provSvc, termProvSvc *provider.Service, generation bool) {
	a.importLegacyProviderHostKeys = termProvSvc.ImportLegacyHostKeys
	if generation {
		if err := provSvc.ValidateLegacyHostKeys(); err != nil && a.log != nil {
			a.log.Warn("cloud provider legacy host-key file could not be loaded", "err", err)
		}
		return
	}
	if err := provSvc.ImportLegacyHostKeys(); err != nil && a.log != nil {
		a.log.Warn("import legacy cloud provider host keys", "err", err)
	}
}
