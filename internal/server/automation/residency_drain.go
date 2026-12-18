package automation

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

type drain struct {
	since time.Time
	// limit is how long requests may run on.
	limit time.Duration
	// grace is the term idle window before zero gateway in-flight work counts
	// as idle (ADR 0096, ADR 0109 decision 2); zero when not guarded.
	grace     time.Duration
	instances []string
	params    map[string]any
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

// yield puts a holder to sleep for a waiter. A holder idle for the reason has
// nothing running and sleeps at once. Otherwise its policy says what becomes
// of the requests still running on the replica (Policy.Drain): cut off at
// once, or new ones go elsewhere (or are held) and those running get the
// time its policy gives them.
func (e *Evaluator) yield(now time.Time, h Holder, reason yieldpolicy.Reason, w waiting) {
	r := e.res
	params := map[string]any{"trigger": TriggerPreempt, "reason": string(reason), "for_deployment": w.id, "instances": h.Instances}
	abort, limit := h.Policy.Drain()
	if reason == yieldpolicy.ReasonIdle {
		e.sleepHolder(h.DeploymentID, h.Instances, false, params)
		return
	}
	if !abort {
		inFlight := r.source.InstancesInFlight(h.Instances)
		grace := drainIdleGrace(h.Policy, limit)
		until, unseen := e.inTermIdleWindow(now, grace)
		if inFlight > 0 || unseen {
			r.actions.Drain(h.DeploymentID, h.Instances, true)
			r.draining[h.DeploymentID] = drain{since: now, limit: limit, grace: grace, instances: h.Instances, params: params}
			r.dueAt(now.Add(limit))
			if inFlight > 0 {
				r.dueAt(now.Add(busyPoll))
			} else {
				r.dueAt(until)
			}
			return
		}
	}
	e.sleepHolder(h.DeploymentID, h.Instances, abort, params)
}

// finishDrains puts each draining holder to sleep once its requests are done
// or its drain time is up, cutting off what still runs.
func (e *Evaluator) finishDrains(now time.Time) {
	r := e.res
	for id, d := range r.draining {
		inFlight := r.source.InstancesInFlight(d.instances)
		until, unseen := e.inTermIdleWindow(now, d.grace)
		if (inFlight > 0 || unseen) && now.Sub(d.since) < d.limit {
			// Its requests may end sooner than the limit: look again soon.
			r.dueAt(d.since.Add(d.limit))
			if inFlight > 0 {
				r.dueAt(now.Add(busyPoll))
			} else {
				r.dueAt(until)
			}
			continue
		}
		delete(r.draining, id)
		e.sleepHolder(id, d.instances, inFlight > 0, d.params)
		r.actions.Drain(id, d.instances, false)
	}
}

// endTerm undoes what the arbiter set on this member's gateway when its
// leadership term ends: the drains it started. A drain lives in the gateway
// of the member that started it, and only the term that started it ends it
// (finishDrains). The next term, on whichever member, starts with none and
// knows nothing of this one's: a drain left on would keep this gateway
// routing nothing to a replica that is awake, holding its requests as if
// it slept, for as long as this member serves. The holder was not put to
// sleep yet, so it serves on; the next term makes it give way again if it
// still must.
func (e *Evaluator) endTerm() {
	r := e.res
	if r == nil {
		return
	}
	for id, d := range r.draining {
		r.actions.Drain(id, d.instances, false)
		delete(r.draining, id)
	}
}
