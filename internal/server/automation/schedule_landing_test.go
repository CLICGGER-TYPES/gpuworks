package automation

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// refusedForLanding is the error the platform answers a sleep with while a
// wake of the instances is in flight (the app adapter wraps the
// SLEEP_WAKE_IN_FLIGHT product error the same way).
var refusedForLanding = fmt.Errorf("%w: SLEEP_WAKE_IN_FLIGHT", ErrWakeLanding)

func sleepAtNine(start time.Time) Schedule {
	return Schedule{ID: 1, DeploymentID: 7, Action: "sleep", SleepLevel: 2, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}
}

// A scheduled sleep that falls due while one replica's wake is in flight
// puts the others to sleep at once and holds that one back, which is no
// failure: the claimed occurrence waits for its wake to land, ordering its
// sleep again each tick, and puts it to sleep once it has.
func TestAScheduledSleepHoldsBackAReplicaStillWaking(t *testing.T) {
	w := newFakeWorld()
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.awakeInsts = map[uint][]string{7: {"a", "b"}}
	w.waking = map[uint][]string{7: {"b"}}
	e, c := newEvaluator(w, nine.Add(time.Minute))
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L2"}) || !slices.Equal(w.events, []string{"7 AUTO_SLEEP"}) || !w.fired[1].Equal(nine) {
		t.Fatalf("with b waking: orders %v events %v claimed %v", w.orders, w.events, w.fired[1])
	}
	if got := w.params[0]["instances"]; !slices.Equal(got.([]string), []string{"a"}) {
		t.Fatalf("AUTO_SLEEP instances = %v, want the replica that slept", got)
	}
	c.t = nine.Add(2 * time.Minute)
	e.Tick()
	if len(w.events) != 1 || w.orders[len(w.orders)-1] != "sleep 7 L2 b" {
		t.Fatalf("while b wakes: orders %v events %v", w.orders, w.events)
	}

	w.waking = nil
	c.t = nine.Add(3 * time.Minute)
	e.Tick()
	e.Tick()
	if !slices.Equal(w.events, []string{"7 AUTO_SLEEP", "7 AUTO_SLEEP"}) || len(e.sleepsAwaiting) != 0 {
		t.Fatalf("once b's wake landed: events %v waiting %v", w.events, e.sleepsAwaiting)
	}
	if p := w.params[1]; !slices.Equal(p["instances"].([]string), []string{"b"}) || p["scheduled_at"] != nine.UTC().Format(time.RFC3339) || p["level"] != 2 {
		t.Fatalf("second AUTO_SLEEP = %v, want b for the 21:00 occurrence", p)
	}
	for _, held := range w.held {
		if !held {
			t.Fatal("a scheduled sleep was not held")
		}
	}
}

// With every replica still waking the order is refused (ErrWakeLanding),
// which is no failure either: the claimed occurrence waits in this term's
// memory and is carried out, for the deployment as a whole, once the wake
// lands; a schedule deleted in the meantime is dropped.
func TestAScheduledSleepOfOnlyWakingReplicasWaitsForThem(t *testing.T) {
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w := newFakeWorld()
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.awakeInsts = map[uint][]string{7: {"a"}}
	w.waking = map[uint][]string{7: {"a"}}
	e, c := newEvaluator(w, nine.Add(time.Minute))
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L2"}) || len(w.events) != 0 || !w.fired[1].Equal(nine) {
		t.Fatalf("refused after the claim: orders %v events %v claimed %v", w.orders, w.events, w.fired[1])
	}
	w.waking = nil
	c.t = nine.Add(6 * time.Minute)
	e.Tick()
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L2", "sleep 7 L2"}) || !slices.Equal(w.events, []string{"7 AUTO_SLEEP"}) {
		t.Fatalf("once the wake landed: orders %v events %v", w.orders, w.events)
	}
	if p := w.params[0]; p["scheduled_at"] != nine.UTC().Format(time.RFC3339) || p["instances"] != nil {
		t.Fatalf("carried out as %v, want the 21:00 occurrence of the whole deployment", p)
	}

	// Deleted while it waited: dropped, not carried out.
	w = newFakeWorld()
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.sleepErr = refusedForLanding
	e, c = newEvaluator(w, nine.Add(time.Minute))
	e.Tick()
	w.sleepErr, w.schedules = nil, nil
	c.t = nine.Add(2 * time.Minute)
	e.Tick()
	if len(w.orders) != 1 || len(w.events) != 0 || len(e.sleepsAwaiting) != 0 {
		t.Fatalf("a deleted schedule's sleep: orders %v events %v waiting %v", w.orders, w.events, e.sleepsAwaiting)
	}
}

// A wait that outlasts the occurrence's catch-up window gives the sleep up,
// with a coded SCHEDULE_ACTION_SKIPPED and never a SCHEDULE_ACTION_FAILED.
// (The guard stops holding a wake back after planning.WakeLandingLimit, far
// shorter; this is the term's memory giving up all the same.)
func TestAScheduledSleepAWakeOutlastsIsSkippedWithACode(t *testing.T) {
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w := newFakeWorld()
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.sleepErr = refusedForLanding
	e, c := newEvaluator(w, nine.Add(time.Minute))
	e.Tick()
	c.t = nine.Add(DefaultCatchUp - time.Minute)
	e.Tick()
	if len(w.events) != 0 {
		t.Fatalf("within the window: events %v", w.events)
	}
	c.t = nine.Add(DefaultCatchUp + time.Minute)
	e.Tick()
	e.Tick()
	if !slices.Equal(w.events, []string{"7 SCHEDULE_ACTION_SKIPPED"}) {
		t.Fatalf("events %v, want one skip", w.events)
	}
	p := w.params[0]
	if p["reason_code"] != ReasonWakeLanding || p["action"] != "sleep" || p["level"] != 2 || p["schedule_id"] != uint(1) ||
		p["trigger"] != TriggerSchedule || p["scheduled_at"] != nine.UTC().Format(time.RFC3339) {
		t.Fatalf("skip params %v", p)
	}
	if len(w.orders) != 2 || !w.fired[1].Equal(nine) {
		t.Fatalf("orders %v claimed %v", w.orders, w.fired[1])
	}
}

// A stale occurrence is only marked handled, as before: no event.
func TestAStaleScheduledSleepWithNoWakeInFlightIsOnlyMarked(t *testing.T) {
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w := newFakeWorld()
	w.schedules = []Schedule{sleepAtNine(nine)}
	e, _ := newEvaluator(w, nine.Add(DefaultCatchUp+time.Minute))
	e.Tick()
	if len(w.orders) != 0 || len(w.events) != 0 || !w.fired[1].Equal(nine) {
		t.Fatalf("orders %v events %v claimed %v", w.orders, w.events, w.fired[1])
	}
}

// The arbiter meets the same refusal when a holder's wake was ordered after
// its look: no failure is recorded, and the next look puts it to sleep.
func TestAYieldRefusedForAWakeInFlightIsNoFailure(t *testing.T) {
	w := newResidencyWorld()
	w.levels[1], w.levels[2] = pol(yieldpolicy.Idle), pol(yieldpolicy.Anytime)
	w.asleep[1] = true
	w.yieldErr = refusedForLanding
	w.blocking[1] = Blocking{Holders: []Holder{{DeploymentID: 2, Policy: pol(yieldpolicy.Anytime)}}}
	w.waiters = []Waiter{{DeploymentID: 1, Policy: pol(yieldpolicy.Idle), Since: t0}}
	e, c := newResidencyEvaluator(w, t0)
	e.residency(c.t)
	if len(w.yields) != 1 || len(w.eventsFor(2)) != 0 {
		t.Fatalf("yields %v events %v, want one refused yield and no event", w.yields, w.eventsFor(2))
	}
	if _, ok := e.res.preempted[2]; ok {
		t.Fatal("a holder that did not sleep was queued to resume")
	}

	w.yieldErr = nil
	c.t = t0.Add(startingPoll)
	e.residency(c.t)
	if got := w.eventsFor(2); len(got) != 1 || got[0] != "2 AUTO_SLEEP preempt/rank" {
		t.Fatalf("events = %v, want the yield on the next look", got)
	}
}

// GWKS-1041: a new leadership term reconstructs held-back replicas from the
// claimed occurrence's AUTO_SLEEP events and puts them to sleep once their
// wake lands (or skips with SLEEP_WAKE_IN_FLIGHT once the catch-up window ends).
func TestNewTermFinishesScheduledSleepForHeldBackReplicaAcrossFailover(t *testing.T) {
	w := newFakeWorld()
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.awakeInsts = map[uint][]string{7: {"a", "b"}}
	w.waking = map[uint][]string{7: {"b"}}

	// Term 1 claims 21:00, sleeps a, and holds b back in memory.
	e1, _ := newEvaluator(w, nine.Add(time.Minute))
	e1.Tick()
	if !slices.Equal(w.events, []string{"7 AUTO_SLEEP"}) {
		t.Fatalf("term 1 events = %v, want one partial AUTO_SLEEP", w.events)
	}

	// Leadership failover: Term 2 starts with a brand-new Evaluator (empty memory).
	e2, c2 := newEvaluator(w, nine.Add(2*time.Minute))
	e2.Tick()
	if len(w.events) != 1 || w.orders[len(w.orders)-1] != "sleep 7 L2 b" {
		t.Fatalf("term 2 while b still wakes: orders %v events %v", w.orders, w.events)
	}

	// b's wake lands -> Term 2 puts b to sleep and writes the second AUTO_SLEEP.
	w.waking = nil
	c2.t = nine.Add(3 * time.Minute)
	e2.Tick()
	e2.Tick()
	if !slices.Equal(w.events, []string{"7 AUTO_SLEEP", "7 AUTO_SLEEP"}) || len(e2.sleepsAwaiting) != 0 {
		t.Fatalf("term 2 after b woke: events %v awaiting %v", w.events, e2.sleepsAwaiting)
	}
	if p := w.params[1]; !slices.Equal(p["instances"].([]string), []string{"b"}) || p["scheduled_at"] != nine.UTC().Format(time.RFC3339) {
		t.Fatalf("term 2 second AUTO_SLEEP = %v, want b for 21:00", p)
	}
}

// GWKS-1041: when every replica was held back before failover (no AUTO_SLEEP
// written yet) and the wake outlasts the catch-up window on the new term, the
// new term records SCHEDULE_ACTION_SKIPPED (SLEEP_WAKE_IN_FLIGHT).
func TestNewTermSkipsAllHeldBackScheduledSleepPastCatchUpWindow(t *testing.T) {
	w := newFakeWorld()
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.awakeInsts = map[uint][]string{7: {"a"}}
	w.waking = map[uint][]string{7: {"a"}}

	e1, _ := newEvaluator(w, nine.Add(time.Minute))
	e1.Tick()
	if len(w.events) != 0 || !w.fired[1].Equal(nine) {
		t.Fatalf("term 1: events %v fired %v", w.events, w.fired[1])
	}

	// Term 2 takes over within catch-up window, restores the pending sleep,
	// then the wake outlasts catch-up.
	e2, c2 := newEvaluator(w, nine.Add(time.Hour))
	e2.Tick()
	if len(w.events) != 0 {
		t.Fatalf("term 2 within window: events %v", w.events)
	}
	c2.t = nine.Add(DefaultCatchUp + time.Minute)
	e2.Tick()
	if !slices.Equal(w.events, []string{"7 SCHEDULE_ACTION_SKIPPED"}) {
		t.Fatalf("term 2 past catch-up: events %v, want SCHEDULE_ACTION_SKIPPED", w.events)
	}
	if p := w.params[0]; p["reason_code"] != ReasonWakeLanding || p["scheduled_at"] != nine.UTC().Format(time.RFC3339) {
		t.Fatalf("term 2 skip params = %v", p)
	}
}

// A transient error from PendingScheduledSleeps (such as a GetDeployment store
// failure) leaves sleepsRestored false so the next tick retries restoration
// instead of permanently dropping held-back replicas.
func TestNewTermRetriesScheduledSleepRestoreAfterTransientError(t *testing.T) {
	nine := time.Date(2026, 4, 6, 9, 0, 0, 0, time.UTC)
	w := newFakeWorld()
	w.schedules = []Schedule{{
		ID: 1, DeploymentID: 7, Action: "sleep",
		Weekdays: AllWeekdays, Minute: 9 * 60, Location: time.UTC, SleepLevel: 1,
		LastFiredAt: nine.Add(-24 * time.Hour),
	}}
	w.awakeInsts = map[uint][]string{7: {"a", "b"}}
	w.waking = map[uint][]string{7: {"b"}}

	e1, _ := newEvaluator(w, nine)
	e1.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L1"}) {
		t.Fatalf("term 1 orders = %v", w.orders)
	}

	// Term 2 starts while PendingScheduledSleeps hits a transient error.
	w.waking = nil
	w.orders = nil
	w.pendingErr = errors.New("transient store read failure")
	e2, _ := newEvaluator(w, nine.Add(2*time.Minute))
	e2.Tick()
	if e2.sleepsRestored {
		t.Fatal("sleepsRestored became true despite transient PendingScheduledSleeps error")
	}
	if len(w.orders) != 0 {
		t.Fatalf("unexpected orders while restore failed: %v", w.orders)
	}

	// Next tick succeeds, restores b, and finishes putting b to sleep.
	w.pendingErr = nil
	e2.Tick()
	if !e2.sleepsRestored {
		t.Fatal("sleepsRestored stayed false after successful restore")
	}
	if !slices.Equal(w.orders, []string{"sleep 7 L1 b"}) {
		t.Fatalf("term 2 retry orders = %v, want [sleep 7 L1 b]", w.orders)
	}
}
