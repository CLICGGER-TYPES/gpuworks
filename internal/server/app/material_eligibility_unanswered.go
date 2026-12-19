//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// Admission without an answer: what an attempt that brought no answer may
// keep, for how long, and how the deadline ends by itself.

// confirmedRecently reports whether the last successful proof is recent
// enough for a renewal without an answer to stand in for it. Called with
// e.mu held.
func (e *materialEligibility) confirmedRecently(now time.Time) bool {
	return !e.answered && !e.provedAt.IsZero() && now.Before(e.provedAt.Add(e.timing.unconfirmedLimit())) && e.peersAnswerWithin(now)
}

// peersAnswerWithin reports whether the peers answered this member within
// the last proof window. A worker without a contact check has no peers to
// ask. Called with e.mu held.
func (e *materialEligibility) peersAnswerWithin(now time.Time) bool {
	return e.contact == nil || (!e.contactAt.IsZero() && now.Before(e.contactAt.Add(e.timing.window())))
}

// carriedUntil bounds a deadline an attempt without an answer may set: the
// unconfirmed limit from the last successful proof, and one proof window from
// when the peers last answered. Called with e.mu held.
func (e *materialEligibility) carriedUntil(deadline time.Time) time.Time {
	if limit := e.provedAt.Add(e.timing.unconfirmedLimit()); limit.Before(deadline) {
		deadline = limit
	}
	if e.contact != nil {
		if limit := e.contactAt.Add(e.timing.window()); limit.Before(deadline) {
			deadline = limit
		}
	}
	return deadline
}

// askPeersAfter runs the contact check after an attempt that brought no
// answer, bounded by the retry interval, and reports whether a majority
// answered and when the check started. It asks nothing after any other
// outcome, without a contact check, or while admission is already closed or
// latched (ADR 0109 decision 11: an expired or closed proof is reopened only
// by a successful proof, never by peer contact).
func (e *materialEligibility) askPeersAfter(ctx context.Context, started time.Time, ready bool, err error) (bool, time.Time) {
	e.mu.Lock()
	contact, interval, window := e.contact, e.interval, e.timing.window()
	now := e.now()
	closed := e.answered || e.deadline.IsZero() || e.lapsedUnseen(now)
	e.mu.Unlock()
	lateSuccess := err == nil && ready && !now.Before(started.Add(window))
	if contact == nil || closed || ctx.Err() != nil || !(lateSuccess || (err != nil && store.ProofUnanswered.Unanswered(err))) {
		return false, time.Time{}
	}
	check, cancel := context.WithTimeout(ctx, interval)
	defer cancel()
	return contact(check), now
}

// closeAdmission ends admission on an answer, an invalidation or Stop.
// Called with e.mu held.
func (e *materialEligibility) closeAdmission() {
	e.answered = true
	e.admitUntil(time.Time{})
}

// admitUntil sets the deadline and arms its expiry, so admission ends at the
// deadline even when no request asks and the proof in progress cannot be
// interrupted. The zero time ends admission now. Called with e.mu held.
func (e *materialEligibility) admitUntil(deadline time.Time) {
	e.deadline = deadline
	if e.expiry != nil {
		e.expiry.Stop()
		e.expiry = nil
	}
	if deadline.IsZero() || e.stopped {
		return
	}
	e.armExpiry(deadline.Sub(e.now()))
}

// expiryRecheck is how soon an expiry that found admission still carried by a
// proof in progress looks again.
const expiryRecheck = time.Second

// armExpiry is called with e.mu held.
func (e *materialEligibility) armExpiry(after time.Duration) {
	var timer *time.Timer
	timer = time.AfterFunc(max(after, 0), func() {
		e.mu.Lock()
		if e.expiry != timer {
			e.mu.Unlock()
			return
		}
		// The clock that sets deadlines may not be the timer's.
		if rest := e.deadline.Sub(e.now()); rest > 0 {
			e.armExpiry(rest)
			e.mu.Unlock()
			return
		}
		e.expiry = nil
		e.mu.Unlock()
		// The request-path check latches the expiry and runs the close.
		e.Eligible()
		// A proof in progress may carry admission past the deadline; then
		// nothing was latched, and the close must not wait for a request.
		e.mu.Lock()
		if !e.deadline.IsZero() && !e.stopped && e.expiry == nil {
			e.armExpiry(expiryRecheck)
		}
		e.mu.Unlock()
	})
	e.expiry = timer
}

// lapsedUnseen reports an expiry that passed while a proof was in flight and
// that nothing has latched yet: the last deadline is over and the in-flight
// bridge no longer holds on what the peers have answered so far. The expiry
// timer latches this when it runs; a result that arrives first must find the
// same, so a peer answer after the lapse does not reopen admission. Called
// with e.mu held.
func (e *materialEligibility) lapsedUnseen(now time.Time) bool {
	return !e.deadline.IsZero() && !now.Before(e.deadline) && !e.confirmedRecently(now)
}

// outlivedWindow reports a proof that ended only because its own window ran
// out: nobody cancelled it, invalidated it or stopped this component. Called
// with e.mu held.
func (e *materialEligibility) outlivedWindow(parent, proofCtx context.Context, epoch uint64) bool {
	return errors.Is(proofCtx.Err(), context.DeadlineExceeded) && parent.Err() == nil &&
		e.epoch == epoch && !e.stopped && (e.runCtx == nil || e.runCtx.Err() == nil)
}

// ranOutUnanswered reports a member whose admission ran out after a proof
// that succeeded, with no refusal or negative verdict since: a renewal that
// ends without an answer then closes as that expiry (proof_expired), whose
// grace window a success, a verdict or the window's end decides (ADR 0109
// decisions 9 and 11). A member that never proved has nothing that ran out.
// Called with e.mu held.
func (e *materialEligibility) ranOutUnanswered(now time.Time) bool {
	return !e.provedAt.IsZero() && e.refusal == "" && !e.negativeVerdict && (e.deadline.IsZero() || !now.Before(e.deadline))
}

// hadNegativeVerdict reports whether a negative verdict or unclassified answer
// arrived since the last successful proof.
func (e *materialEligibility) hadNegativeVerdict() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.negativeVerdict
}

// undisturbed reports a proof nobody cancelled, invalidated or stopped and
// whose context has not ended by itself either: the caller knows by the clock
// that its window is over. Called with e.mu held.
func (e *materialEligibility) undisturbed(parent, proofCtx context.Context, epoch uint64) bool {
	return proofCtx.Err() == nil && parent.Err() == nil &&
		e.epoch == epoch && !e.stopped && (e.runCtx == nil || e.runCtx.Err() == nil)
}

// unconfirmedDeadline is how long admission continues after an attempt that
// brought no answer: one more proof window, never past the unconfirmed limit
// counted from the last successful proof. Called with e.mu held.
func (e *materialEligibility) unconfirmedDeadline(now time.Time) time.Time {
	return e.carriedUntil(now.Add(e.timing.window()))
}
