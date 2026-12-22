//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// The proof's window, cadence, retry interval and readiness margin come from
// the cluster's storage tier: material_proof_timing.go.

// Eligibility holds a short-lived, in-memory result of the full
// candidate material proof. The deadline starts before the proof reads its
// first byte, so a slow proof cannot extend the age of its earliest read.
// An ordinary request reads Eligible only; it never scans material files.
type Eligibility struct {
	mu        sync.Mutex
	proofSlot chan struct{}
	now       func() time.Time
	// prove runs one proof. A refusal of a member (materialmodel.CauseMemberRefused)
	// in its error closes admission at once, so it must return only the
	// refusal of the proving member itself; thisMembersVerdict is the exit
	// that guarantees it.
	prove    func(context.Context) (bool, error)
	timing   ProofTiming
	interval time.Duration
	idleRest time.Duration
	deadline time.Time
	bridging bool
	provedAt time.Time
	// answered is set when an answer other than success, an invalidation or
	// Stop was seen since the last successful proof. From then on an attempt
	// that brings no answer extends nothing; only a successful proof clears it.
	answered bool
	// negativeVerdict is set when a non-refusal negative verdict or
	// unclassified answer was seen since the last successful proof (not a bare
	// expiry or no-answer). Expiry after one closes as materialmodel.CloseProofFailed with
	// proof_missing and opens no grace window (ADR 0109 decision 9, GWKS-1117).
	negativeVerdict bool
	// refusal is the refusal code of the database's refusal of this member
	// that a proof ended on, cleared by the next successful proof. While it
	// stands the closed member answers with it, not "no proof yet".
	refusal string
	// managementClose records the last membership or own-trust-root negative
	// cause that closed this member; cleared only by a successful proof
	// (ADR 0109 decision 19).
	managementClose materialmodel.AdmissionCloseCause
	membershipClose materialmodel.AdmissionCloseCause
	// superseded is the refusal behind materialmodel.RefusalDataSuperseded, for its
	// coded answer (docs/adr/0137); nil otherwise.
	superseded           *clustergeneration.SupersededError
	expiry               *time.Timer
	epoch                uint64
	cancel               context.CancelFunc
	proofCtx             context.Context
	proofParent          context.Context
	proofEpoch           uint64
	runCtx               context.Context
	running              bool
	stopped              bool
	onInvalidated        func(materialmodel.AdmissionCloseCause)
	onInvalidatedVerdict func(materialmodel.AdmissionCloseCause, bool)
	// onOutcome is told, after a proof was decided and any invalidation it
	// caused was delivered, whether it was accepted as a fresh confirmation.
	onOutcome func(proved bool)
	proving   atomic.Bool
	// contact asks the peers whether they still answer this member
	// (material_peer_contact.go); nil leaves the carry-over unconditional,
	// for a worker that has no peers to ask. contactAt is when the peers
	// last answered: a successful proof, or a contact check that a
	// majority answered.
	contact   func(context.Context) bool
	contactAt time.Time
	// peerRecheck wakes the asking of the peers while a renewal is in
	// flight (material_peer_recheck.go); nil when none is.
	peerRecheck chan struct{}
	// upgrade is told whether each renewal was blocked by a cluster upgrade
	// (material_upgrade_block.go); nil tells nobody.
	upgrade     UpgradeHold
	leaderWatch func() (cluster.NodeLeader, <-chan struct{})
}

func NewEligibility(now func() time.Time, prove func(context.Context) (bool, error), interval time.Duration) *Eligibility {
	if now == nil {
		now = time.Now
	}
	if interval <= 0 {
		interval = ReproofInterval
	}
	slot := make(chan struct{}, 1)
	slot <- struct{}{}
	return &Eligibility{proofSlot: slot, now: now, prove: prove, timing: ProofTimingFor(storagetier.Standard), interval: interval, idleRest: interval}
}

// setProofTiming makes the worker run at a tier's timing: its window, its
// retry interval and, after a success, a rest that starts the next renewal
// one cadence after the last one started. It is a no-op after Run starts.
func (e *Eligibility) setProofTiming(timing ProofTiming) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running || e.stopped {
		return
	}
	e.timing, e.interval, e.idleRest = timing, timing.interval, timing.cadence()
}

// setPeerContact makes the carry-over of an unanswered renewal conditional on
// the peers' answers (ADR 0109 decision 11). It is a no-op after Run starts.
func (e *Eligibility) setPeerContact(contact func(context.Context) bool) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running || e.stopped {
		return
	}
	e.contact = contact
}

// setIdleRest replaces the rest after a successful proof. It is a no-op after
// Run starts. The retry cadence after a failed proof stays the interval.
func (e *Eligibility) setIdleRest(rest time.Duration) {
	if e == nil || rest <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running || e.stopped {
		return
	}
	e.idleRest = rest
}

func (e *Eligibility) setOnInvalidated(fn func(materialmodel.AdmissionCloseCause)) {
	e.mu.Lock()
	e.onInvalidated = fn
	e.onInvalidatedVerdict = nil
	e.mu.Unlock()
}

func (e *Eligibility) setOnOutcome(fn func(proved bool)) {
	e.mu.Lock()
	e.onOutcome = fn
	e.mu.Unlock()
}

// Eligible is the request-path check. Expiry is latched so a wall-clock
// correction cannot resurrect a result that has already expired.
func (e *Eligibility) Eligible() bool {
	return e.EligibleFor(0)
}

// refusedAs is the refusal code of the database's refusal a proof last ended
// on, or empty when the last proof was not refused.
func (e *Eligibility) refusedAs() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.refusal
}

// EligibleFor additionally requires enough remaining proof lifetime for the
// caller's next bounded operation. Insufficient headroom does not expire the
// proof or change ordinary business admission.
func (e *Eligibility) EligibleFor(minRemaining time.Duration) bool {
	ready, _, _ := e.eligibleForResult(minRemaining)
	return ready
}

// Diagnostics use the same decision and clock sample, without a second probe.
func (e *Eligibility) eligibleForResult(minRemaining time.Duration) (bool, string, time.Duration) {
	if e == nil {
		return false, "proof_missing", 0
	}
	e.mu.Lock()
	if e.stopped || e.deadline.IsZero() || (e.runCtx != nil && e.runCtx.Err() != nil) {
		reason := "proof_missing"
		if e.stopped {
			reason = "stopped"
		} else if !e.deadline.IsZero() {
			reason = "run_canceled"
		} else if e.refusal != "" {
			reason = e.refusal
		}
		e.mu.Unlock()
		return false, reason, 0
	}
	if e.proofCtx != nil && e.outlivedWindow(e.proofParent, e.proofCtx, e.proofEpoch) && e.confirmedRecently(e.now()) {
		// The proof in progress only ran out of its own window; see Reprove.
		// This check may run before the proof's own cancellation callback.
		e.admitUntil(e.unconfirmedDeadline(e.now()))
		e.proofCtx = nil
	}
	if e.proofCtx != nil && e.proofCtx.Err() != nil {
		e.closeAdmission()
		onInvalidated := e.onInvalidated
		e.mu.Unlock()
		if onInvalidated != nil {
			onInvalidated(materialmodel.CloseProofCanceled)
		}
		return false, "proof_canceled", 0
	}
	now := e.now()
	remaining := e.deadline.Sub(now)
	if e.proving.Load() && !e.deadline.IsZero() && !now.Before(e.deadline.Add(-e.timing.margin())) {
		e.wakePeerRecheck()
	}
	if !e.deadline.IsZero() && !now.Before(e.deadline) {
		// A reproof that has not finished is not a negative answer. A successor
		// proof that started while the last result was still valid, or one that
		// is already proving, keeps ordinary admission until that attempt's own
		// context ends. Proofs are serialized, so a slow renewal would otherwise
		// close every member together. A grant that needs headroom still waits
		// for a published proof.
		if (e.bridging || e.proving.Load()) && e.proofCtx != nil && e.proofCtx.Err() == nil && e.confirmedRecently(now) {
			e.mu.Unlock()
			if minRemaining <= 0 {
				return true, "", 0
			}
			return false, "headroom", 0
		}
		cause, reason := materialmodel.CloseProofExpired, "expired"
		if e.negativeVerdict {
			cause, reason = materialmodel.CloseProofFailed, "proof_missing"
		}
		e.admitUntil(time.Time{})
		e.bridging = false
		// An expiry is not reopened by a renewal without an answer; only a
		// successful proof clears this.
		e.answered = true
		onInvalidated := e.onInvalidated
		e.mu.Unlock()
		if onInvalidated != nil {
			onInvalidated(cause)
		}
		return false, reason, remaining
	}
	ready := minRemaining <= 0 || proofRemains(e.deadline, now, minRemaining)
	e.mu.Unlock()
	if !ready {
		return false, "headroom", remaining
	}
	return true, "", remaining
}

// waitForActiveProof yields warm verification to one captured renewal, for at
// most one existing reproof interval or the current result's remaining lifetime.
// This bounds scheduling only; the caller still obtains every fresh grant.
func (e *Eligibility) waitForActiveProof(ctx context.Context, maxWait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e == nil {
		return nil
	}
	e.mu.Lock()
	proofCtx := e.proofCtx
	now := e.now()
	waitFor := e.interval
	if remaining := e.deadline.Sub(now); remaining < waitFor {
		waitFor = remaining
	}
	if maxWait > 0 && maxWait < waitFor {
		waitFor = maxWait
	}
	wait := !e.stopped && !e.deadline.IsZero() &&
		(e.runCtx == nil || e.runCtx.Err() == nil) &&
		proofCtx != nil && proofCtx.Err() == nil &&
		waitFor > 0 && now.Before(e.deadline)
	e.mu.Unlock()
	if wait {
		timer := time.NewTimer(waitFor)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-proofCtx.Done():
		case <-timer.C:
		case <-e.proofSlot:
			e.proofSlot <- struct{}{}
		}
	}
	return ctx.Err()
}

// Invalidate closes eligibility immediately and cancels a proof in progress.
// A late success from that proof cannot reopen the gate. cause is why, as
// the caller knows it.
func (e *Eligibility) Invalidate(cause materialmodel.AdmissionCloseCause) {
	e.invalidateWithVerdict(cause, true)
}

// Reprove performs one full proof outside the request path. A proof may renew
// eligibility only if it finished within the same invalidation epoch and
// within the eligibility window measured from its start.
func (e *Eligibility) Reprove(ctx context.Context) (bool, error) {
	if e == nil || e.prove == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		e.Invalidate(materialmodel.CloseProofRunCanceled)
		return false, err
	}
	select {
	case <-ctx.Done():
		e.Invalidate(materialmodel.CloseProofRunCanceled)
		return false, ctx.Err()
	case <-e.proofSlot:
	}
	defer func() { e.proofSlot <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		e.Invalidate(materialmodel.CloseProofRunCanceled)
		return false, err
	}
	e.mu.Lock()
	if e.stopped || (e.runCtx != nil && e.runCtx.Err() != nil) {
		e.mu.Unlock()
		return false, nil
	}
	proofCtx, cancel := context.WithTimeout(ctx, e.timing.window())
	e.cancel = cancel
	e.proofCtx = proofCtx
	epoch := e.epoch
	e.proofParent, e.proofEpoch = ctx, epoch
	started := e.now()
	e.bridging = !e.deadline.IsZero() && started.Before(e.deadline)
	e.mu.Unlock()
	callbackDone := make(chan struct{})
	stopOnCancel := context.AfterFunc(proofCtx, func() {
		defer close(callbackDone)
		e.mu.Lock()
		if e.proofCtx != proofCtx || e.epoch != epoch {
			e.mu.Unlock()
			return
		}
		if e.outlivedWindow(ctx, proofCtx, epoch) && e.confirmedRecently(e.now()) {
			// The proof only ran out of its own window. That is no answer
			// about this member, so admission continues on the last
			// confirmation, up to the unconfirmed limit.
			e.admitUntil(e.unconfirmedDeadline(e.now()))
			e.proofCtx = nil
			e.mu.Unlock()
			return
		}
		cause := materialmodel.CloseProofContextEnd
		if e.outlivedWindow(ctx, proofCtx, epoch) && e.ranOutUnanswered(e.now()) {
			// Its window ran out after admission had: the expiry, as when
			// the result arrives first, and not another reason.
			cause = materialmodel.CloseProofExpired
		}
		e.epoch++
		e.closeAdmission()
		onInvalidated := e.onInvalidated
		e.mu.Unlock()
		if onInvalidated != nil {
			onInvalidated(cause)
		}
	})

	// Hold this across completion so a transport refresh does not take the
	// leader writer while this proof is still publishing its result.
	e.proving.Store(true)
	defer e.proving.Store(false)
	stopRecheck := e.startPeerRecheck(proofCtx)
	peers := &RenewalPeers{}
	ready, err := e.prove(WithRenewalPeers(proofCtx, peers))
	stopRecheck()
	peersAnswered, checkedAt := e.askPeersAfter(ctx, started, ready, err)
	e.mu.Lock()
	if e.lapsedUnseen(e.now()) {
		// Decided on what the peers had answered before this result, as the
		// expiry timer would have decided had it run first.
		e.answered = true
	}
	if peersAnswered && checkedAt.After(e.contactAt) {
		e.contactAt = checkedAt
	}
	e.cancel = nil
	e.proofCtx = nil
	e.bridging = false
	// An answer of "not ready" is a verdict even when it arrives late.
	verdict := err == nil && !ready
	now := e.now()
	attemptDeadline := started.Add(e.timing.window())
	// The window is over when the clock says so, whether or not the proof
	// context's own timer has run yet: a proof whose stages time out at the
	// window's end, or a process that was not scheduled across it, returns
	// here first.
	pastWindow := !now.Before(attemptDeadline)
	// A success that arrives after its window proves nothing about now; it
	// is no answer, exactly as when the context had already ended.
	lateSuccess := err == nil && ready && pastWindow
	if err == nil && proofCtx.Err() != nil {
		err = proofCtx.Err()
	}
	// Three kinds of outcome besides success:
	//   - no answer: every cause is an expired deadline, no leader to ask, or
	//     a leader not read in time. It keeps a result still inside its
	//     window; past it, the attempt's own start, or for a proof that
	//     outlived its window one more window, bounds admission, never beyond
	//     the unconfirmed limit. Otherwise one blip closes every member.
	//   - a refusal of this member by the database: closes at once, also
	//     inside a live window and also when it arrives after the window.
	//   - any other answer ("not ready", an error nothing classifies): a read
	//     cut by a leadership change looks the same, so the earlier result
	//     keeps its own window, but the answer is latched:
	//     no later attempt without an answer extends admission.
	// Cancellation and an invalidation close at once. Only a successful proof
	// reopens what an answer or an invalidation closed.
	noAnswer := lateSuccess || (!verdict && materialmodel.ProofUnanswered.Unanswered(err))
	// A member whose data a restore superseded is refused as the database
	// refuses a revoked one: at once, and until the process ends (ADR 0137).
	var superseded *clustergeneration.SupersededError
	refused := materialmodel.Causes(err, materialmodel.CauseMemberRefused) != 0 || errors.As(err, &superseded)
	live := proofCtx.Err() == nil && !pastWindow && e.epoch == epoch && !e.stopped
	unexpired := !e.deadline.IsZero() && now.Before(e.deadline)
	outlived := noAnswer && (e.outlivedWindow(ctx, proofCtx, epoch) || (pastWindow && e.undisturbed(ctx, proofCtx, epoch))) && e.confirmedRecently(now)
	proved := err == nil && ready && live && now.Before(attemptDeadline)
	keepEarlier := !proved && !refused && live && unexpired
	renewAttempt := !keepEarlier && noAnswer && live && now.Before(attemptDeadline) && e.confirmedRecently(now)
	invalidated := !proved && !keepEarlier && !renewAttempt && !outlived
	notifyInvalidated := invalidated && e.epoch == epoch
	// No answer after the admission ran out is the expiry itself, not a
	// verdict: it closes as one, so a grace window that the expiry opened
	// stays open until a success or its own end (decisions 9 and 11).
	closeCause := materialmodel.CloseProofFailed
	if noAnswer && !refused && ctx.Err() == nil && !e.stopped && e.ranOutUnanswered(now) {
		closeCause = materialmodel.CloseProofExpired
	}
	switch {
	case proved:
		e.provedAt, e.answered, e.negativeVerdict, e.refusal, e.superseded, e.managementClose, e.membershipClose = started, false, false, "", nil, "", ""
		if started.After(e.contactAt) {
			e.contactAt = started
		}
		e.admitUntil(attemptDeadline)
	case keepEarlier:
		if !noAnswer {
			e.answered, e.negativeVerdict = true, true
		}
		ready = false
	case renewAttempt:
		// Not a successful proof: provedAt stays, so a write gate stops
		// treating the closure as transient before this deadline ends.
		e.admitUntil(e.carriedUntil(attemptDeadline))
		ready = false
	case outlived:
		e.admitUntil(e.unconfirmedDeadline(now))
		ready = false
	default:
		if e.epoch == epoch {
			e.closeAdmission()
		}
		if !noAnswer && !refused && ctx.Err() == nil && !e.stopped {
			e.negativeVerdict = true
		}
		if refused {
			e.refusal = materialmodel.RefusalMemberRevoked
			switch {
			case superseded != nil:
				e.refusal, e.superseded = materialmodel.RefusalDataSuperseded, superseded
			case materialmodel.Causes(err, materialmodel.CauseIdentityConflict) != 0:
				e.refusal = materialmodel.RefusalIdentityConflict
			}
		}
		ready = false
	}
	onInvalidated, onOutcome, hold := e.onInvalidated, e.onOutcome, e.upgrade
	e.mu.Unlock()
	// An already-started callback must finish before the slot can admit a
	// replacement proof; it may still be withdrawing the previous routes.
	if !stopOnCancel() {
		<-callbackDone
	}
	// Before the close it may cause, so that the close answers as it should.
	e.noteRenewal(hold, peers, proved, verdict || refused)
	if notifyInvalidated && onInvalidated != nil {
		onInvalidated(closeCause)
	}
	if onOutcome != nil {
		onOutcome(proved)
	}
	cancel()
	return ready, err
}

// successRest computes scheduling headroom only; it never publishes authority.
// It never reaches into the reserve of the proof just published, so the next
// renewal starts with the whole reserve left.
func (e *Eligibility) successRest() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	remaining := e.deadline.Sub(e.now())
	reserve := e.timing.reserve()
	// Check before subtracting: a zero deadline can saturate Sub at MinInt64.
	if remaining <= reserve {
		return 0
	}
	return min(e.idleRest, remaining-reserve)
}

// Run proves on startup and refreshes at a bounded cadence. A definitive
// failure closes eligibility. A deadline exceeded while an earlier proof is
// still inside its window leaves that proof in place. Later successful
// proofs may restore a closed member. The caller must cancel ctx before
// releasing the Store used by prove.
func (e *Eligibility) Run(ctx context.Context) {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.running || e.stopped {
		e.mu.Unlock()
		return
	}
	e.running = true
	e.runCtx = ctx
	e.mu.Unlock()
	defer e.Stop()
	ticker := time.NewTicker(e.interval)
	defer ticker.Stop()
	for {
		beforeLeader, _ := e.watchLeader()
		ready, err := e.Reprove(ctx)
		if ready && err == nil {
			// A slow success can leave an old tick pending. Rest only inside
			// the existing proof lifetime, reserving two bounded grants; this
			// does not extend eligibility or promise another proof will finish.
			quiet := e.successRest()
			if quiet > 0 {
				timer := time.NewTimer(quiet)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			ticker.Reset(e.interval)
			continue
		}
		if !e.Eligible() {
			ticker.Reset(e.interval)
		}
		if !e.waitRetry(ctx, ticker.C, beforeLeader) {
			return
		}
	}
}

// Stop permanently closes this App incarnation's result and cancels its
// in-flight proof. A restarted App needs a fresh component and full proof.
func (e *Eligibility) Stop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stopped = true
	e.epoch++
	e.closeAdmission()
	cancel := e.cancel
	onInvalidated := e.onInvalidated
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if onInvalidated != nil {
		onInvalidated(materialmodel.CloseProofStopped)
	}
}
