//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/requestdrain"
)

// closedBusinessGeneration borrows the closed App's Store and listeners. A
// timed-out shutdown retains this owner so Close can wait again before Store
// or observability resources are released.
type closedBusinessGeneration struct {
	owner     *App
	business  *App
	phaseMu   sync.Mutex
	stopping  bool
	stopOnce  sync.Once
	setupDone chan struct{}
	done      chan struct{}
	stopErr   error
	cancel    context.CancelFunc
	// requests are the business requests this generation admitted; a
	// withdraw drains them for a bounded time before its sessions end.
	requests *requestdrain.Set
	started  bool
	workers  *businessWorkers
	// stopSessions closes the member-session route this generation opened.
	stopSessions func() error
	public       *businessHandlerDrain
	enrollment   *enrollmentHandlerDrain
}

func (g *closedBusinessGeneration) Stopping() bool {
	g.phaseMu.Lock()
	defer g.phaseMu.Unlock()
	return g.stopping
}

// markStopping marks the generation's hub: the member's process stops, so
// the agents' sessions end keeping their nodes (Hub.MarkStopping).
func (g *closedBusinessGeneration) markStopping() {
	if g.business != nil && g.business.hub != nil {
		g.business.hub.MarkStopping()
	}
}

// noteObservationStart resets the generation's session-observation clock when
// business resumes from a proof-expiry grace window (ADR 0147 decision 5).
func (g *closedBusinessGeneration) noteObservationStart() {
	if g.business != nil && g.business.hub != nil {
		g.business.hub.NoteObservationStart()
	}
}

func (g *closedBusinessGeneration) BeginStop() {
	g.stopOnce.Do(func() {
		g.owner.store.SuspendBusinessWrites()
		g.phaseMu.Lock()
		g.stopping = true
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		g.public, _ = g.owner.businessHTTP.withdrawBusinessHandler(canceled)
		if g.business != nil && g.business.enrollment != nil && g.owner.enrollment != nil {
			g.enrollment, _ = g.owner.enrollment.withdrawPreparedHandlerAndWait(canceled)
		}
		if g.cancel != nil {
			g.cancel()
		}
		if g.requests != nil {
			// New requests are refused from here on; the admitted ones run
			// out the same drain on a stop as on a withdraw (ADR 0112), which
			// the listener's own shutdown runs alongside.
			g.requests.Drain(generationRequestDrain)
		}
		g.phaseMu.Unlock()
		go g.drain()
	})
}

// admittedRequests is the request set of the generation this App retains,
// nil when none is retained or it has not activated (generation_requests.go).
func (a *App) admittedRequests() *requestdrain.Set {
	g, ok := a.currentClosedBusiness().(*closedBusinessGeneration)
	if !ok || g == nil {
		return nil
	}
	g.phaseMu.Lock()
	defer g.phaseMu.Unlock()
	return g.requests
}

func (g *closedBusinessGeneration) Wait(ctx context.Context) error {
	select {
	case <-g.done:
		return g.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *closedBusinessGeneration) drain() {
	defer close(g.done)
	<-g.setupDone
	a := g.business
	if g.cancel != nil {
		g.cancel()
	}
	if g.started {
		// Requests held for a wake are refused with their own answer.
		a.proxy.StopHolding()
	}
	if g.requests != nil {
		// Admitted requests, inference streams included, run until they end
		// or the drain's bound cuts them; the sessions they ride on stay
		// until then (ADR 0109 decision 9, GWKS-801).
		<-g.requests.Done()
	}
	if g.started {
		a.hub.StopSessions()
	}
	if g.stopSessions != nil {
		g.stopErr = errors.Join(g.stopErr, g.stopSessions())
	}
	// Requests admitted to this generation finish through its handlers;
	// its workers may still complete some of them.
	if g.public != nil {
		g.stopErr = errors.Join(g.stopErr, g.public.wait(context.Background()))
	}
	if g.workers != nil {
		// The owner must keep observability open until accounting and ingest
		// have actually finished, even after their grace periods expire.
		g.workers.stop()
	}
	if g.enrollment != nil {
		g.stopErr = errors.Join(g.stopErr, g.enrollment.wait(context.Background()))
	}
	g.stopErr = errors.Join(g.stopErr, g.owner.store.CloseBusinessWrites(context.Background()))
	g.owner.store.SetSecretbox(nil)
	g.owner.store.ReleaseNodeAdmission()
	// The generation borrowed the member's store: Close releases only what
	// its assembly opened.
	g.stopErr = errors.Join(g.stopErr, a.Close())
}
