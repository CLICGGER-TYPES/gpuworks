//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// proofGrace is the grace window of one closed member. While it is open the
// installed generation stays (agent sessions, the member route, the workers
// other than the controller), and nothing is admitted: the gate and the
// member route refuse with proof_expired, business writes stay suspended and
// the controller is held stopped. The window is in memory only.
type proofGrace struct {
	mu sync.Mutex
	// window overrides the proof's window W; tests shorten it.
	window     time.Duration
	active     bool
	seq        uint64
	suspension store.BusinessWriteSuspension
	timer      *time.Timer
	// wake tells the controller supervisor that the window opened or
	// closed, so that it acts now rather than on its next observation.
	wakeOnce sync.Once
	wake     chan struct{}
}

// Active reports an open grace window; a nil grace never has one.
func (g *proofGrace) Active() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

// Wake is signalled each time the window opens or closes; nil for a nil
// grace.
func (g *proofGrace) Wake() <-chan struct{} {
	if g == nil {
		return nil
	}
	g.wakeOnce.Do(func() { g.wake = make(chan struct{}, 1) })
	return g.wake
}

func (g *proofGrace) signal() {
	g.Wake()
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// end closes window seq (any window for seq 0) and reports whether it was
// open. Called without g.mu.
func (g *proofGrace) end(seq uint64) bool {
	g.mu.Lock()
	if !g.active || (seq != 0 && g.seq != seq) {
		g.mu.Unlock()
		return false
	}
	g.active = false
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.mu.Unlock()
	g.signal()
	return true
}

// leadsUnlessHeld is the controller supervisor's one condition for running
// the controller: this member leads the database and no grace window holds
// scheduling. The supervisor (superviseControllerFrom) is the one owner of
// whether the controller runs; the window is only an input to it. The window
// is read before and after the observation, so a window that opens while
// the observation is in flight is not missed.
func (g *proofGrace) leadsUnlessHeld(leads func(context.Context) (bool, error)) func(context.Context) (bool, error) {
	if g == nil {
		return leads
	}
	return func(ctx context.Context) (bool, error) {
		if g.Active() {
			return false, nil
		}
		local, err := leads(ctx)
		if g.Active() {
			return false, nil
		}
		return local, err
	}
}

// enterProofGrace opens the grace window for a bare proof expiry: a member
// whose generation is installed and not stopping, and whose proof's owner
// has no refusal or negative verdict. It suspends business writes for a later
// same-generation reopen, holds the controller stopped, and reports whether
// the window is open. A proof that succeeded while the window opened reopens
// at once.
//
// The window is one proof window W at the member's storage tier: a renewal
// that started by the expiry ends one way or the other within it
// (docs/adr/0109-member-serving-state.md, decisions 9 and 10).
func (a *App) enterProofGrace() bool {
	if a.store == nil {
		return false
	}
	owner := a.currentClosedBusiness()
	if owner == nil || owner.Stopping() {
		return false
	}
	eligibility := a.currentClosedMaterialEligibility()
	if eligibility.refusedAs() != "" || eligibility.hadNegativeVerdict() {
		return false
	}
	g := &a.proofGrace
	g.mu.Lock()
	if g.active {
		g.mu.Unlock()
		return true
	}
	g.active = true
	g.seq++
	seq := g.seq
	g.suspension = a.store.SuspendBusinessWritesForReopen()
	window := g.window
	if window <= 0 {
		window = eligibility.proofWindow()
	}
	g.timer = time.AfterFunc(window, func() { a.proofGraceRanOut(seq) })
	g.mu.Unlock()
	// A member connection must not be admitted from a list confirmed while
	// this member's own admission was open, as on any close.
	a.store.ForgetConfirmedClusterMembership()
	g.signal()
	if a.log != nil {
		a.log.Info("material proof ran out with no verdict; business is refused and the generation is kept for the grace window",
			"window", window)
	}
	// A proof that succeeded between the expiry and this point reported
	// its outcome before the window was open.
	a.resumeFromProofGrace()
	return true
}

// proofGraceRanOut withdraws the generation when window seq ends without a
// valid proof, as a close does without the window.
func (a *App) proofGraceRanOut(seq uint64) {
	g := &a.proofGrace
	g.mu.Lock()
	open := g.active && g.seq == seq
	g.mu.Unlock()
	if !open {
		return
	}
	if a.log != nil {
		a.log.Info("material proof grace window ran out; withdrawing the business generation")
	}
	// Stop first, so that the stopping generation's controller supervisor
	// sees its context end rather than the end of the window.
	if owner := a.currentClosedBusiness(); owner != nil {
		owner.BeginStop()
	}
	g.end(seq)
}

// proofOutcome is told what each proof attempt ended on. Inside the grace
// window any outcome that leaves the proof valid again resumes the member;
// the eligibility check in ReopenBusinessWrites decides, not proved. A
// verdict is not handled here: it closes admission (closeProofFailed), and
// closeBusinessAdmission ends the window and withdraws the generation.
func (a *App) proofOutcome(proved bool) {
	a.resumeFromProofGrace()
	if proved && a.businessHTTP != nil {
		// A reopening after a cluster upgrade ends when business opens.
		a.businessHTTP.noteOpen()
	}
}

// resumeFromProofGrace ends the grace window when the proof is valid again:
// it checks the proof, reopens business writes for the same generation
// (ReopenBusinessWrites asks the barrier's eligibility once more and does not
// wait for transactions still in flight), which also reopens admission, and
// lets the controller supervisor lead again. It does nothing outside a window
// or while the proof is still not valid.
func (a *App) resumeFromProofGrace() {
	g := &a.proofGrace
	g.mu.Lock()
	if !g.active {
		g.mu.Unlock()
		return
	}
	suspension, seq := g.suspension, g.seq
	g.mu.Unlock()
	// The proof first, whatever the store's barrier would say: a store
	// without one reopens anything.
	if !a.currentClosedMaterialEligibility().Eligible() {
		return
	}
	err := a.store.ReopenBusinessWrites(suspension)
	if errors.Is(err, store.ErrBusinessWritesResuspended) {
		// Whatever suspended writes again withdraws the generation, or is
		// about to; make sure the window does not keep it.
		a.proofGraceRanOut(seq)
		return
	}
	if err != nil {
		// Not valid yet: stay in the window, which still bounds it.
		return
	}
	// Reset the retained generation's session-observation clock before ending
	// the grace window so requests admitted immediately do not see a stale
	// observation start before runLeaderTerm wakes asynchronously (ADR 0147
	// decision 5).
	if g, ok := a.currentClosedBusiness().(interface{ noteObservationStart() }); ok {
		g.noteObservationStart()
	}
	if !g.end(seq) {
		// The window ended while the store reopened; whatever ended it
		// suspended writes again.
		return
	}
	if a.log != nil {
		a.log.Info("material proof is valid again inside the grace window; business reopened for the same generation")
	}
}

// closedBusinessStopWanted reports that the generation loop should withdraw
// owner: it is stopping, or the proof is not ready and no grace window
// keeps the generation.
func (a *App) closedBusinessStopWanted(owner revocableBusiness, ready bool) bool {
	return owner.Stopping() || (!ready && !a.proofGrace.Active())
}

// heldInProofGrace reports that the closed member a business generation
// belongs to is in its proof-expiry grace window. The generation's own App
// holds no proof (only the closed member does), so the member route asks
// through the generation's runtime.
func (a *App) heldInProofGrace() bool {
	if a == nil {
		return false
	}
	runtime, ok := a.ha.(*memberRuntime)
	return ok && runtime.grace.Active()
}
