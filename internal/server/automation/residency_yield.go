package automation

import (
	"errors"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

type yieldMember struct {
	order YieldOrder
	// deadline is set while a wait-mode holder drains before the group
	// sleeps; zero for an abort holder or one that had nothing running.
	deadline time.Time
	params   map[string]any
	// policy, reason and drain terms are the qualification the batch was
	// assembled on. A delayed group revalidates them before it sleeps.
	policy     yieldpolicy.Policy
	reason     yieldpolicy.Reason
	drainAbort bool
	drainLimit time.Duration
	// drainGrace is the term idle window before zero gateway in-flight work
	// counts as idle (ADR 0096, ADR 0109 decision 2); zero when not guarded.
	drainGrace time.Duration
}

type yieldBatch struct {
	members []yieldMember
	waiter  waiting
}

// inTermIdleWindow reports whether this leadership term has not yet observed
// a full idle window of length window since it began (e.started), and when
// that window ends. While it holds on a cluster member, zero gateway
// in-flight work does not prove an instance is idle: streams started before
// failover may still run on the previous leader's retired data lane (ADR 0096,
// ADR 0109 decision 2).
func (e *Evaluator) inTermIdleWindow(now time.Time, window time.Duration) (time.Time, bool) {
	if !e.termIdleGrace || window <= 0 || e.started.IsZero() {
		return time.Time{}, false
	}
	until := e.started.Add(window)
	if now.Before(until) {
		return until, true
	}
	return time.Time{}, false
}

// drainIdleGrace is the idle window a wait-mode drain observes from term
// start on a cluster member before treating zero gateway in-flight work as
// idle: the policy's own idle window, falling back to the drain limit.
func drainIdleGrace(p yieldpolicy.Policy, limit time.Duration) time.Duration {
	if idle := p.IdleRelease(); idle > 0 {
		return idle
	}
	return limit
}

// yieldTogether lets in-flight requests finish as the holders' policies
// allow. It does not put one holder to sleep while others are still draining.
func (e *Evaluator) yieldTogether(now time.Time, holders []Holder, reasons []yieldpolicy.Reason, w waiting) {
	r := e.res
	batch := &yieldBatch{members: make([]yieldMember, len(holders)), waiter: w}
	draining := false
	for i, h := range holders {
		member := &batch.members[i]
		member.order = YieldOrder{DeploymentID: h.DeploymentID, Instances: append([]string(nil), h.Instances...)}
		member.params = map[string]any{"trigger": TriggerPreempt, "reason": string(reasons[i]), "for_deployment": w.id, "instances": h.Instances}
		member.policy = h.Policy
		member.reason = reasons[i]
		member.drainAbort, member.drainLimit = h.Policy.Drain()
		member.drainGrace = drainIdleGrace(h.Policy, member.drainLimit)
		if reasons[i] == yieldpolicy.ReasonIdle {
			continue
		}
		member.order.Abort = member.drainAbort
		if !member.drainAbort {
			inFlight := r.source.InstancesInFlight(h.Instances)
			until, unseen := e.inTermIdleWindow(now, member.drainGrace)
			if inFlight > 0 || unseen {
				member.deadline = now.Add(member.drainLimit)
				r.actions.Drain(h.DeploymentID, h.Instances, true)
				r.dueAt(member.deadline)
				if inFlight > 0 {
					r.dueAt(now.Add(busyPoll))
				} else {
					r.dueAt(until)
				}
				draining = true
			}
		}
	}
	if !draining {
		e.sleepYieldBatch(batch)
		return
	}
	for _, member := range batch.members {
		r.draining[member.order.DeploymentID] = batch
	}
}

// finishDrains waits for the last holder in each batch. At that point the
// product action can read current policies and admit and write all sleeps.
// waiters is the evaluation's waiter snapshot: a batch whose waiter is gone
// or changed is released before its holders' deadlines are waited on, and
// the same snapshot is reused to revalidate what is about to be ordered.
// A resume is not in Waiters; its own terms are checked when the batch is
// ready to act.
func (e *Evaluator) finishDrains(now time.Time, waiters []Waiter, waitersOK bool) {
	r := e.res
	for id, batch := range r.draining {
		if id != batch.members[0].order.DeploymentID {
			continue
		}
		if !waitersOK {
			// The waiter list could not be read: read state is unknown, so
			// keep the batch's due time in view without releasing or acting
			// on it, and always schedule a retry even if a deadline has
			// already passed so draining holds cannot stall.
			for i := range batch.members {
				member := &batch.members[i]
				if !member.deadline.IsZero() {
					if now.Before(member.deadline) {
						r.dueAt(member.deadline)
					}
					r.dueAt(now.Add(busyPoll))
				}
			}
			continue
		}
		waiterPolicy, ok := e.currentWaiterPolicy(batch.waiter, waiters)
		if !ok || waiterPolicy != batch.waiter.policy {
			r.releaseDrains(batch)
			continue
		}
		// Revalidate the blocking holders and each member's current
		// qualification before deciding whether to wait on any deadline. A
		// member that no longer yields releases the whole group, even while
		// a peer still has a long drain to run.
		valid, reasons := e.revalidateDrains(now, batch, waiterPolicy)
		if !valid {
			r.releaseDrains(batch)
			continue
		}
		// A deadline that has run out on a holder still serving is not a
		// reason to wait further: the group acts on it now and the order
		// cuts that holder off. Only a deadline still in the future holds
		// the group back and asks for an earlier look.
		ready := true
		var newDrains []int
		for i := range batch.members {
			member := &batch.members[i]
			reason := reasons[i]
			member.reason = reason
			member.params["reason"] = string(reason)
			if reason == yieldpolicy.ReasonIdle {
				member.order.Abort = false
				continue
			}
			busy := r.source.InstancesInFlight(member.order.Instances) > 0
			until, unseen := e.inTermIdleWindow(now, member.drainGrace)
			if member.deadline.IsZero() && !member.drainAbort && (busy || unseen) {
				// A wait-mode holder that was idle when the batch formed has
				// no deadline yet. If it is serving now (or still inside the
				// leadership term idle grace), start its drain under the same
				// deadline rather than sleeping it with no cutoff.
				newDrains = append(newDrains, i)
				ready = false
				continue
			}
			if (busy || unseen) && now.Before(member.deadline) {
				r.dueAt(member.deadline)
				if busy {
					r.dueAt(now.Add(busyPoll))
				} else {
					r.dueAt(until)
				}
				ready = false
			}
			member.order.Abort = busy || (member.deadline.IsZero() && member.drainAbort)
		}
		if len(newDrains) > 0 {
			for _, i := range newDrains {
				member := &batch.members[i]
				member.deadline = now.Add(member.drainLimit)
				r.actions.Drain(member.order.DeploymentID, member.order.Instances, true)
				r.dueAt(member.deadline)
				if r.source.InstancesInFlight(member.order.Instances) > 0 {
					r.dueAt(now.Add(busyPoll))
				} else if until, unseen := e.inTermIdleWindow(now, member.drainGrace); unseen {
					r.dueAt(until)
				}
			}
			continue
		}
		if ready {
			e.sleepYieldBatch(batch)
			r.releaseDrains(batch)
		}
	}
}

// revalidateDrains rechecks what the batch was assembled on before its
// delayed sleep acts: the waiter still waits on the same terms, the same
// holders still block it, and each holder still qualifies under its current
// policy and activity. It returns each member's current reason so a
// qualification that moves from one yield reason to another keeps the
// member's original deadline. If anything no longer applies, the group gives
// up its holds and is planned again from the current state.
func (e *Evaluator) revalidateDrains(now time.Time, batch *yieldBatch, waiterPolicy yieldpolicy.Policy) (bool, []yieldpolicy.Reason) {
	r := e.res
	w := batch.waiter
	blocking, err := r.source.Blocking(w.id)
	if err != nil || blocking.Blocked || len(blocking.Holders) != len(batch.members) {
		return false, nil
	}
	if w.resume && len(blocking.Holders) > 0 {
		return false, nil
	}
	holders := make(map[uint]int, len(blocking.Holders))
	for i, holder := range blocking.Holders {
		if _, duplicate := holders[holder.DeploymentID]; duplicate {
			return false, nil
		}
		holders[holder.DeploymentID] = i
	}
	reasons := make([]yieldpolicy.Reason, len(batch.members))
	for i := range batch.members {
		member := &batch.members[i]
		at, ok := holders[member.order.DeploymentID]
		if !ok {
			return false, nil
		}
		holder := blocking.Holders[at]
		if !sameInstances(holder.Instances, member.order.Instances) {
			return false, nil
		}
		if holder.Starting || holder.Waking || holder.Policy != member.policy {
			return false, nil
		}
		abort, limit := holder.Policy.Drain()
		if abort != member.drainAbort || limit != member.drainLimit {
			return false, nil
		}
		// holderState records the start of a holder's serving turn, which
		// must not happen until the group is confirmed. Read the state with
		// the same rules without mutating the arbiter's turn bookkeeping.
		state := e.holderStateRead(now, holder)
		reason, yields := yieldpolicy.Yields(state, yieldpolicy.Waiter{Policy: waiterPolicy})
		if !yields {
			return false, nil
		}
		reasons[i] = reason
	}
	return true, reasons
}

// sameInstances says two instance sets name the same replicas without
// duplicates. Order does not matter: admission may read the same cards in a
// different order on each evaluation, while a replacement still changes the
// set.
func sameInstances(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, id := range a {
		if _, duplicate := seen[id]; duplicate {
			return false
		}
		seen[id] = struct{}{}
	}
	for _, id := range b {
		if _, ok := seen[id]; !ok {
			return false
		}
		delete(seen, id)
	}
	return true
}

// holderStateRead is holderState without its effect on turn or starting
// bookkeeping, for checking whether a delayed batch still qualifies.
func (e *Evaluator) holderStateRead(now time.Time, h Holder) yieldpolicy.Holder {
	r := e.res
	since := e.started
	if at, ok := r.awakeAt[h.DeploymentID]; ok && at.After(since) {
		since = at
	}
	// turnStart caches its answer; use the same cached start without writing
	// a new entry for a holder the delayed group may no longer act on.
	start := since
	turn := h.Policy.Turn()
	if turn > 0 && len(h.Instances) > 0 {
		key := strings.Join(slices.Sorted(slices.Values(h.Instances)), ",")
		if seen, ok := r.awakeSeen[h.DeploymentID]; ok && seen.instances == key && now.Sub(seen.read) < awakeRecheck {
			if seen.ok && !seen.at.After(now) {
				start = seen.at
			}
		} else if at, found := r.source.AwakeSince(h.DeploymentID, h.Instances, turn); found && !at.After(now) {
			start = at
		}
		if at, ok := r.awakeAt[h.DeploymentID]; ok && at.After(start) {
			start = at
		}
	}
	out := yieldpolicy.Holder{Policy: h.Policy, AwakeFor: now.Sub(start)}
	act := r.source.Activity(h.DeploymentID)
	out.Busy = act.InFlight > 0 || act.Held > 0
	if !out.Busy {
		last := since
		if act.LastRequest.After(last) {
			last = act.LastRequest
		}
		out.IdleFor = now.Sub(last)
	}
	return out
}

// currentWaiterPolicy reads the waiter as it is now: still listed with its
// requests, or still a wakeable sleeper for a resume.
func (e *Evaluator) currentWaiterPolicy(w waiting, waiters []Waiter) (yieldpolicy.Policy, bool) {
	r := e.res
	if w.resume {
		return r.source.Wakeable(w.id)
	}
	for _, cur := range waiters {
		if cur.DeploymentID == w.id && cur.Place == w.place {
			return cur.Policy, true
		}
	}
	return yieldpolicy.Policy{}, false
}

func (r *residencyState) releaseDrains(batch *yieldBatch) {
	for _, member := range batch.members {
		id := member.order.DeploymentID
		delete(r.draining, id)
		if !member.deadline.IsZero() {
			r.actions.Drain(id, member.order.Instances, false)
		}
	}
}

// endTerm removes the routing holds that belong to this leadership term.
func (e *Evaluator) endTerm() {
	if e.res != nil {
		for id, batch := range e.res.draining {
			if id != batch.members[0].order.DeploymentID {
				continue
			}
			e.res.releaseDrains(batch)
		}
	}
}

func (e *Evaluator) sleepYieldBatch(batch *yieldBatch) {
	orders := make([]YieldOrder, len(batch.members))
	for i, member := range batch.members {
		member.params["abort"] = member.order.Abort
		order := member.order
		order.Record = copyParams(member.params)
		orders[i] = order
	}
	_, failed, err := e.res.actions.YieldGroup(orders)
	if err != nil {
		if failed < 0 || failed >= len(batch.members) {
			failed = 0
		}
		member := batch.members[failed]
		e.recordHolderSleep(member.order.DeploymentID, member.params, err)
		return
	}
	for _, member := range batch.members {
		e.recordHolderSleep(member.order.DeploymentID, member.params, nil)
	}
}

func (e *Evaluator) sleepHolder(id uint, instances []string, abort bool, params map[string]any) {
	params["abort"] = abort
	_, err := e.res.actions.Yield(id, instances, abort, copyParams(params))
	e.recordHolderSleep(id, params, err)
}

func (e *Evaluator) recordHolderSleep(id uint, params map[string]any, err error) {
	r := e.res
	if errors.Is(err, ErrWakeLanding) {
		// Its wake was ordered since the look. Judge it again once it serves.
		r.dueAt(e.now().Add(startingPoll))
		return
	}
	if err != nil {
		failed := copyParams(params)
		failed["action"] = "sleep"
		failed["reason"] = err.Error()
		if code, ok := codeOf(err); ok {
			failed["reason_code"] = code
		}
		e.actions.Record(id, EventScheduleActionFailed, failed)
		return
	}
	delete(r.awakeAt, id)
	delete(r.awakeSeen, id)
	if to, ok := params["for_deployment"].(uint); ok {
		r.yieldedFor[id] = yielded{to: to, at: e.now()}
	}
	if policy, ok := r.source.Wakeable(id); ok && policy.Preemptible() {
		r.preempted[id] = e.now()
	}
}
