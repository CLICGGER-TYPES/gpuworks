//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/hub"
)

// revocableBusiness retains every resource borrowed by one joined business
// generation until its HTTP requests, transactions, sessions, and workers drain.
type revocableBusiness interface {
	BeginStop()
	Stopping() bool
	Wait(context.Context) error
}

func (a *App) retainClosedBusiness(owner revocableBusiness) error {
	a.closedBusinessMu.Lock()
	defer a.closedBusinessMu.Unlock()
	if a.closedBusiness != nil {
		return errors.New("previous business generation is still draining")
	}
	a.closedBusiness = owner
	return nil
}

func (a *App) currentClosedBusiness() revocableBusiness {
	a.closedBusinessMu.Lock()
	defer a.closedBusinessMu.Unlock()
	return a.closedBusiness
}

func (a *App) stopClosedBusiness(ctx context.Context) error {
	owner := a.currentClosedBusiness()
	if owner == nil {
		return nil
	}
	// BeginStop withdraws routes synchronously, but it may first wait for an
	// activation phase. Let the caller's deadline cover that wait as well as
	// the subsequent request, transaction, and worker drain. The owner stays
	// retained when the deadline expires.
	go owner.BeginStop()
	err := owner.Wait(ctx)
	if err != nil && ctx.Err() != nil {
		return err
	}
	a.closedBusinessMu.Lock()
	if a.closedBusiness == owner {
		a.closedBusiness = nil
	}
	a.closedBusinessMu.Unlock()
	return err
}

// closeBusinessAdmission is safe in the material invalidation callback. It
// closes Store admission first and starts route withdrawal without waiting for
// old work, which the owner drains separately.
func (a *App) closeBusinessAdmission(cause admissionCloseCause) {
	a.closeBusinessAdmissionVerdict(cause, true)
}

func (a *App) closeBusinessAdmissionVerdict(cause admissionCloseCause, isVerdict bool) {
	if isVerdict && a.businessHTTP != nil && slices.Contains(verdictCloseCauses, cause) {
		// A verdict is not hidden behind a cluster upgrade.
		a.businessHTTP.hold.verdict(cause)
	}
	if cause == closeProofExpired && a.enterProofGrace() {
		// A bare expiry keeps the generation for the grace window
		// (closed_business_grace.go); admission is closed all the same.
		a.admissionJournal.closed(a.log, cause)
		return
	}
	// Any other close withdraws as before, and ends a grace window.
	if a.singleMemberTrust != nil {
		if !singleMemberTrustClosesOn(cause) {
			return
		}
		a.singleMemberTrust.close(cause, a.store)
		if a.store != nil {
			a.store.ForgetConfirmedClusterMembership()
		}
	} else if a.store != nil {
		a.store.SuspendBusinessWrites()
		// A member connection must not be admitted from a list confirmed
		// before this member's own admission closed, whatever closed it.
		a.store.ForgetConfirmedClusterMembership()
	}

	if owner := a.currentClosedBusiness(); owner != nil {
		owner.BeginStop()
	}
	// After BeginStop, as when the window runs out: the stopping
	// generation's controller supervisor sees its context end first.
	a.proofGrace.end(0)
	a.admissionJournal.closed(a.log, cause)
	if a.log != nil {
		// Every close, including those the journal leaves out.
		a.log.Debug("closed business admission invalidated", "caller", string(cause))
	}
}

// logger is the App's log, or the process default without one.
func (a *App) logger() *slog.Logger {
	if a.log != nil {
		return a.log
	}
	return slog.Default()
}

// markServerStopping is Hub.MarkStopping for a closed member whose process
// stops: the agents' sessions are in the hub of its business generation, so
// it marks that hub, and activateClosedBusiness marks the hub of a generation
// that activates after it. The member calls it before anything in it sees
// the stop (runClosedJoinedWithMaterialInterval). A stopped member whose store
// began its stop does not serve again in this process (errStoppedMemberRun);
// one stopped before that starts its next Run unmarked.
func (a *App) markServerStopping() {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok {
		return
	}
	runtime.stopping.Store(true)
	if g, ok := a.currentClosedBusiness().(interface{ markStopping() }); ok {
		g.markStopping()
	}
}

// serverStopping reports markServerStopping.
func (a *App) serverStopping() bool {
	runtime, ok := a.ha.(*memberRuntime)
	return ok && runtime.stopping.Load()
}

// startGenerationSessions opens session admission on the hub of a business
// generation being activated. A member already stopping marks it at once,
// after StartSessions, which clears the mark: markServerStopping either found
// the generation retained (retainClosedBusiness comes first) or set the flag
// read here, so the generation's sessions keep their nodes either way.
func (a *App) startGenerationSessions(h *hub.Hub) {
	h.StartSessions()
	if a.serverStopping() {
		h.MarkStopping()
	}
}
