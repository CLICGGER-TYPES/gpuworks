package automation

import (
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// waitPolicy is a policy that yields when busy and lets requests drain for sec.
func waitPolicy(yield string, sec int) yieldpolicy.Policy {
	p := pol(yield)
	p.Unfinished, p.UnfinishedWaitSec = yieldpolicy.UnfinishedWait, sec
	return p
}

// A holder that was idle when a group formed may accept a request while a
// peer drains. It is still yielding by the same rank reason; its new request
// must drain under the policy's deadline instead of being slept without one,
// and the holder is cut off once that deadline passes.
func TestABusyHolderStartingDuringADrainDrainsBeforeTheGroupSleeps(t *testing.T) {
	w := newResidencyWorld()
	const a, b, waiter = 1, 2, 3
	anytime := waitPolicy(yieldpolicy.Anytime, 10)
	waiterPolicy := pol(yieldpolicy.TimeSlice)
	holders := []Holder{
		{DeploymentID: a, Instances: []string{"a"}, Policy: anytime},
		{DeploymentID: b, Instances: []string{"b"}, Policy: anytime},
	}
	w.levels[a], w.levels[b], w.levels[waiter] = anytime, anytime, waiterPolicy
	w.asleep[waiter] = true
	// A is idle but its last request is recent enough to keep the rank reason
	// instead of becoming an idle release.
	w.activity[a] = Activity{LastRequest: t0}
	w.activity[b] = Activity{InFlight: 1, LastRequest: t0}
	w.inFlight["b"] = 1
	w.waiters = []Waiter{{DeploymentID: waiter, Policy: waiterPolicy, Since: t0}}
	w.blocking[waiter] = Blocking{Holders: holders}
	e, c := newResidencyEvaluator(w, t0)

	e.residency(c.t)
	if !slices.Equal(w.drains, []string{"2 b true"}) || len(w.yields) != 0 {
		t.Fatalf("initial drains=%v yields=%v", w.drains, w.yields)
	}

	// A accepts a long request while B drains, one second after the batch
	// formed: its idle time is still well below the idle release (30 s), so
	// it keeps yielding by the same rank reason.
	w.inFlight["a"] = 1
	w.activity[a] = Activity{InFlight: 1, LastRequest: t0}
	// B finishes its request.
	w.inFlight["b"] = 0
	w.activity[b] = Activity{LastRequest: t0}

	c.t = t0.Add(time.Second)
	e.residency(c.t)
	if !slices.Equal(w.drains, []string{"2 b true", "1 a true"}) || len(w.yields) != 0 {
		t.Fatalf("handoff drains=%v yields=%v, want A draining before any sleep", w.drains, w.yields)
	}

	// Within A's deadline the group still waits for A's request.
	c.t = t0.Add(5 * time.Second)
	e.residency(c.t)
	if len(w.yields) != 0 {
		t.Fatalf("slept before A's drain deadline: %v", w.yields)
	}

	// At the deadline A is still busy: both sleep, A cut off.
	c.t = t0.Add(11 * time.Second)
	e.residency(c.t)
	if !slices.Equal(w.yields, []string{"1 abort=true", "2 abort=false"}) {
		t.Fatalf("yields=%v, want A aborted at its deadline and B not aborted", w.yields)
	}
	if !slices.Equal(w.drains, []string{"2 b true", "1 a true", "1 a false", "2 b false"}) {
		t.Fatalf("drains=%v, want both routing holds released after the sleep", w.drains)
	}
	// A sleep takes both holders off the waiter's cards: a later look sees
	// nothing blocking it and orders nothing more.
	w.blocking[waiter] = Blocking{}
	c.t = c.t.Add(busyPoll)
	e.residency(c.t)
	if len(w.yields) != 2 || len(w.drains) != 4 || len(w.events) != 2 {
		t.Fatalf("slept holders were touched again: yields=%v drains=%v events=%v", w.yields, w.drains, w.events)
	}
}

// A peer that goes idle after the batch formed still qualifies (by idleness
// rather than rank), so its reason change must not discard the original drain
// deadline of a holder that is still busy. Once that deadline passes the group
// acts: the busy holder is cut off and the idle peer sleeps normally.
func TestAnIdlePeerDoesNotRestartADrainingHoldersDeadline(t *testing.T) {
	w := newResidencyWorld()
	const a, b, waiter = 1, 2, 3
	idleSec, waitSec := 15, 20
	anytime := yieldpolicy.Build(yieldpolicy.Anytime, yieldpolicy.Overrides{
		IdleSec: &idleSec, Unfinished: yieldpolicy.UnfinishedWait, UnfinishedWaitSec: &waitSec,
	})
	waiterPolicy := pol(yieldpolicy.TimeSlice)
	holders := []Holder{
		{DeploymentID: a, Instances: []string{"a"}, Policy: anytime},
		{DeploymentID: b, Instances: []string{"b"}, Policy: anytime},
	}
	w.levels[a], w.levels[b], w.levels[waiter] = anytime, anytime, waiterPolicy
	w.asleep[waiter] = true
	w.activity[a] = Activity{LastRequest: t0}
	w.activity[b] = Activity{InFlight: 1, LastRequest: t0}
	w.inFlight["b"] = 1
	w.waiters = []Waiter{{DeploymentID: waiter, Policy: waiterPolicy, Since: t0}}
	w.blocking[waiter] = Blocking{Holders: holders}
	e, c := newResidencyEvaluator(w, t0)

	e.residency(c.t)
	if !slices.Equal(w.drains, []string{"2 b true"}) || len(w.yields) != 0 {
		t.Fatalf("initial drains=%v yields=%v", w.drains, w.yields)
	}

	// B finishes; A takes a long request and starts draining until t=21.
	w.inFlight["b"], w.activity[b] = 0, Activity{LastRequest: t0}
	w.inFlight["a"], w.activity[a] = 1, Activity{InFlight: 1, LastRequest: t0}
	c.t = t0.Add(time.Second)
	e.residency(c.t)
	if !slices.Equal(w.drains, []string{"2 b true", "1 a true"}) || len(w.yields) != 0 {
		t.Fatalf("handoff drains=%v yields=%v", w.drains, w.yields)
	}

	// At t=21 A is still busy and B has now been idle for 16 s, so B
	// qualifies by idleness while A still qualifies by rank. A's expired
	// deadline must not be restarted.
	c.t = t0.Add(21 * time.Second)
	e.residency(c.t)
	if !slices.Equal(w.yields, []string{"1 abort=true", "2 abort=false"}) {
		t.Fatalf("yields=%v, want A aborted at its original deadline and B asleep normally", w.yields)
	}
	if !slices.Equal(w.drains, []string{"2 b true", "1 a true", "1 a false", "2 b false"}) {
		t.Fatalf("drains=%v, want A drained once and both holds released", w.drains)
	}
}

// Narrowing admission may list the same holders, and the same replica's
// instances, in another order on each poll. That is not a change to what
// blocks the waiter: the batch keeps its original order and deadlines, and a
// replacement still invalidates it.
func TestHolderAndInstanceReorderingKeepsDrainDeadlines(t *testing.T) {
	const a, b, waiter = 1, 2, 3
	anytime := waitPolicy(yieldpolicy.Anytime, 20)
	waiterPolicy := pol(yieldpolicy.TimeSlice)
	setup := func(t *testing.T) (*residencyWorld, *Evaluator, *clock) {
		t.Helper()
		w := newResidencyWorld()
		holders := []Holder{
			{DeploymentID: a, Instances: []string{"a-1", "a-2"}, Policy: anytime},
			{DeploymentID: b, Instances: []string{"b-1"}, Policy: anytime},
		}
		w.levels[a], w.levels[b], w.levels[waiter] = anytime, anytime, waiterPolicy
		w.asleep[waiter] = true
		w.activity[a] = Activity{InFlight: 1, LastRequest: t0}
		w.activity[b] = Activity{InFlight: 1, LastRequest: t0}
		w.inFlight["a-1"], w.inFlight["b-1"] = 1, 1
		w.waiters = []Waiter{{DeploymentID: waiter, Policy: waiterPolicy, Since: t0}}
		w.blocking[waiter] = Blocking{Holders: holders}
		e, c := newResidencyEvaluator(w, t0)
		e.residency(c.t)
		if !slices.Equal(w.drains, []string{"1 a-1,a-2 true", "2 b-1 true"}) || len(w.yields) != 0 {
			t.Fatalf("initial drains=%v yields=%v", w.drains, w.yields)
		}
		return w, e, c
	}

	t.Run("holder and instance permutations keep the original deadline", func(t *testing.T) {
		w, e, c := setup(t)
		permuted := []Holder{
			{DeploymentID: b, Instances: []string{"b-1"}, Policy: anytime},
			{DeploymentID: a, Instances: []string{"a-2", "a-1"}, Policy: anytime},
		}
		w.blocking[waiter] = Blocking{Holders: permuted}
		c.t = t0.Add(2 * time.Second)
		e.residency(c.t)
		if !slices.Equal(w.drains, []string{"1 a-1,a-2 true", "2 b-1 true"}) || len(w.yields) != 0 {
			t.Fatalf("reordering restarted drains: drains=%v yields=%v", w.drains, w.yields)
		}

		// Keep the permutation through the original deadline.
		c.t = t0.Add(20 * time.Second)
		e.residency(c.t)
		if !slices.Equal(w.yields, []string{"1 abort=true", "2 abort=true"}) {
			t.Fatalf("yields=%v, want one group in the original batch order", w.yields)
		}
		if !slices.Equal(w.drains, []string{"1 a-1,a-2 true", "2 b-1 true", "1 a-1,a-2 false", "2 b-1 false"}) {
			t.Fatalf("drains=%v, want no intermediate release or second drain", w.drains)
		}
	})

	t.Run("replacing an instance invalidates the batch", func(t *testing.T) {
		w, e, c := setup(t)
		w.blocking[waiter] = Blocking{Holders: []Holder{
			{DeploymentID: a, Instances: []string{"a-1", "a-3"}, Policy: anytime},
			{DeploymentID: b, Instances: []string{"b-1"}, Policy: anytime},
		}}
		c.t = t0.Add(2 * time.Second)
		e.residency(c.t)
		if len(w.yields) != 0 {
			t.Fatalf("stale batch acted after instance replacement: yields=%v", w.yields)
		}
		want := []string{
			"1 a-1,a-2 true", "2 b-1 true",
			"1 a-1,a-2 false", "2 b-1 false",
			"1 a-1,a-3 true", "2 b-1 true",
		}
		if !slices.Equal(w.drains, want) {
			t.Fatalf("drains=%v, want release and replan against the new instance", w.drains)
		}
	})
}

// A batch whose waiter was cancelled must not keep draining its holders while
// an unrelated peer is busy. On a successful waiter refresh the obsolete batch
// is released at once, with no sleep orders or events.
func TestACancelledWaiterReleasesObsoleteDrainHolds(t *testing.T) {
	w := newResidencyWorld()
	const a, b, waiter = 1, 2, 3
	anytime := waitPolicy(yieldpolicy.Anytime, 600)
	waiterPolicy := pol(yieldpolicy.TimeSlice)
	holders := []Holder{
		{DeploymentID: a, Instances: []string{"a"}, Policy: anytime},
		{DeploymentID: b, Instances: []string{"b"}, Policy: anytime},
	}
	w.levels[a], w.levels[b], w.levels[waiter] = anytime, anytime, waiterPolicy
	w.asleep[waiter] = true
	w.activity[a] = Activity{InFlight: 1, LastRequest: t0}
	w.activity[b] = Activity{InFlight: 1, LastRequest: t0}
	w.inFlight["a"], w.inFlight["b"] = 1, 1
	w.waiters = []Waiter{{DeploymentID: waiter, Policy: waiterPolicy, Since: t0}}
	w.blocking[waiter] = Blocking{Holders: holders}
	e, c := newResidencyEvaluator(w, t0)

	e.residency(c.t)
	if !slices.Equal(w.drains, []string{"1 a true", "2 b true"}) || len(w.yields) != 0 {
		t.Fatalf("initial drains=%v yields=%v", w.drains, w.yields)
	}

	// The only waiter is cancelled. A finishes; B stays busy for its whole
	// 600-second drain limit.
	w.waiters = nil
	w.inFlight["a"] = 0
	w.activity[a] = Activity{LastRequest: t0}
	c.t = t0.Add(time.Second)
	e.residency(c.t)
	if !slices.Equal(w.drains, []string{"1 a true", "2 b true", "1 a false", "2 b false"}) {
		t.Fatalf("drains=%v, want both routing holds released on the next evaluation", w.drains)
	}
	if len(w.yields) != 0 || len(w.events) != 0 {
		t.Fatalf("obsolete batch acted: yields=%v events=%v", w.yields, w.events)
	}
	if len(e.res.draining) != 0 {
		t.Fatalf("draining batches left: %v", e.res.draining)
	}
}

// A transient Waiters() read failure at or after a holder's drain deadline
// must still schedule a retry so the gateway drain hold cannot stall until an
// unrelated demand nudge arrives.
func TestWaitersReadErrorPastDrainDeadlineSchedulesRetry(t *testing.T) {
	w := newResidencyWorld()
	const holderID, waiterID = 1, 2
	anytime := waitPolicy(yieldpolicy.Anytime, 10)
	waiterPolicy := pol(yieldpolicy.TimeSlice)
	holders := []Holder{{DeploymentID: holderID, Instances: []string{"h-1"}, Policy: anytime}}
	w.levels[holderID], w.levels[waiterID] = anytime, waiterPolicy
	w.asleep[waiterID] = true
	w.activity[holderID] = Activity{InFlight: 1, LastRequest: t0}
	w.inFlight["h-1"] = 1
	w.waiters = []Waiter{{DeploymentID: waiterID, Policy: waiterPolicy, Since: t0}}
	w.blocking[waiterID] = Blocking{Holders: holders}
	e, c := newResidencyEvaluator(w, t0)

	e.residency(c.t)
	if !slices.Equal(w.drains, []string{"1 h-1 true"}) || len(w.yields) != 0 {
		t.Fatalf("initial drains=%v yields=%v", w.drains, w.yields)
	}

	// Past the drain deadline, Waiters() fails transiently: must not act or
	// release, and must still schedule a retry after busyPoll.
	w.waitersErr = errors.New("db busy")
	c.t = t0.Add(15 * time.Second)
	e.residency(c.t)
	if len(w.yields) != 0 || len(w.drains) != 1 {
		t.Fatalf("acted during waiters error: yields=%v drains=%v", w.yields, w.drains)
	}
	after, ok := e.residencyDue()
	if !ok || after != busyPoll {
		t.Fatalf("residencyDue after waiters error past deadline = (%v, %v), want (%v, true)", after, ok, busyPoll)
	}

	// Once Waiters() recovers on the retry, the overdue drain finishes cleanly.
	w.waitersErr = nil
	c.t = c.t.Add(busyPoll)
	e.residency(c.t)
	if !slices.Equal(w.yields, []string{"1 abort=true"}) {
		t.Fatalf("yields after recovery = %v, want [1 abort=true]", w.yields)
	}
	if !slices.Equal(w.drains, []string{"1 h-1 true", "1 h-1 false"}) {
		t.Fatalf("drains after recovery = %v, want drain released", w.drains)
	}
}
