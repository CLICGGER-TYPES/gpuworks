package automation

import (
	"errors"
	"time"
)

// A schedule's sleep is not ordered for an instance whose wake is in flight:
// the order would read as landed on the engine's report from before the
// wake (ADR 0059, 2026-12-09 amendment, decision 8). The others sleep, and
// the order holds that one back (SleepResult.HeldBack); the occurrence
// waits for its wake to land, in sleepsAwaiting, and then puts it to sleep
// too. A wake that does not land within the bound holds nothing back from
// then on, so the wait ends with the sleep. Across a leader change or restart
// within the catch-up window, a new term reconstructs sleepsAwaiting once
// from the claimed occurrences' AUTO_SLEEP events and the deployments'
// current instances (restorePendingScheduledSleeps, GWKS-1041). An occurrence
// the wait outlasts past the catch-up window is given up with a coded
// SCHEDULE_ACTION_SKIPPED.

// ReasonWakeLanding is the reason_code of a scheduled sleep given up because
// a wake outlasted its window: the code of the refusal it kept meeting
// (messages.ErrorSleepWakeInFlight, pinned by a test in the app package).
const ReasonWakeLanding = "SLEEP_WAKE_IN_FLIGHT"

// SleepResult is a sleep ordered: the level, and when the order held
// instances back because their wake had not landed, those (HeldBack) and the
// ones it put to sleep (Slept).
type SleepResult struct {
	Level    int
	Slept    []string
	HeldBack []string
}

// PendingScheduledSleep is a claimed sleep occurrence within the catch-up
// window reconstructed by a new term from the event log: Instances are the
// awake or waking instances still owed this occurrence (nil when no replica
// of the deployment was slept yet).
type PendingScheduledSleep struct {
	ScheduleID uint
	At         time.Time
	Instances  []string
}

// awaitingSleep is a scheduled sleep carried out but for the instances held
// back (nil: all of them).
type awaitingSleep struct {
	at        time.Time
	instances []string
}

// restorePendingScheduledSleeps reconstructs sleepsAwaiting once per term from
// claimed sleep occurrences within the catch-up window whose replicas were not
// all put to sleep before the previous term ended.
func (e *Evaluator) restorePendingScheduledSleeps(now time.Time, schedules []Schedule) {
	if e.sleepsRestored {
		return
	}
	pending, err := e.source.PendingScheduledSleeps(schedules, now, e.catchUp)
	if err != nil {
		e.log.Warn("automation: restore pending scheduled sleeps", "err", err)
		return
	}
	e.sleepsRestored = true
	for _, p := range pending {
		if _, ok := e.sleepsAwaiting[p.ScheduleID]; ok {
			continue
		}
		if e.sleepsAwaiting == nil {
			e.sleepsAwaiting = map[uint]awaitingSleep{}
		}
		e.sleepsAwaiting[p.ScheduleID] = awaitingSleep{at: p.At, instances: p.Instances}
	}
	if len(pending) > 0 {
		e.log.Info("automation: restored pending scheduled sleeps from event log", "count", len(pending))
	}
}

// sleepScheduled puts a schedule's deployment to sleep, or the named
// instances of it, writing AUTO_SLEEP in the same transaction for what slept;
// what the order held back waits for its wake to land.
func (e *Evaluator) sleepScheduled(s Schedule, at time.Time, instances []string, params map[string]any) error {
	result, err := e.actions.Sleep(s.DeploymentID, s.SleepLevel, true, instances, copyParams(params))
	if errors.Is(err, ErrWakeLanding) {
		e.awaitLanding(s, at, instances)
		return nil
	}
	if err != nil {
		return err
	}
	if len(result.HeldBack) > 0 {
		e.awaitLanding(s, at, result.HeldBack)
	}
	return nil
}

// awaitLanding keeps what a claimed sleep occurrence held back until its
// wake lands.
func (e *Evaluator) awaitLanding(s Schedule, at time.Time, instances []string) {
	if e.sleepsAwaiting == nil {
		e.sleepsAwaiting = map[uint]awaitingSleep{}
	}
	e.sleepsAwaiting[s.ID] = awaitingSleep{at: at, instances: instances}
	e.log.Info("automation: scheduled sleep waits for a wake to land", "schedule", s.ID, "deployment", s.DeploymentID, "instances", instances)
}

// sleepsLanding orders again the sleeps of what claimed occurrences held
// back: each sleeps once its wake has landed, or has not within the bound.
// One the wait outlasts past the catch-up window is given up. A schedule
// deleted or changed to another action since is dropped.
func (e *Evaluator) sleepsLanding(now time.Time, schedules []Schedule) {
	if len(e.sleepsAwaiting) == 0 {
		return
	}
	byID := make(map[uint]Schedule, len(schedules))
	for _, s := range schedules {
		byID[s.ID] = s
	}
	for id, waiting := range e.sleepsAwaiting {
		s, ok := byID[id]
		if !ok || s.Action != "sleep" {
			delete(e.sleepsAwaiting, id)
			continue
		}
		delete(e.sleepsAwaiting, id)
		if now.Sub(waiting.at) > e.catchUp {
			e.wakeOutlasted(s, waiting.at)
			continue
		}
		params := map[string]any{
			"trigger": TriggerSchedule, "schedule_id": s.ID, "scheduled_at": waiting.at.UTC().Format(time.RFC3339), "level": s.SleepLevel,
		}
		e.carried(s, params, e.sleepScheduled(s, waiting.at, waiting.instances, params))
	}
}

// wakeOutlasted records a scheduled sleep given up because a wake in flight
// outlasted its window.
func (e *Evaluator) wakeOutlasted(s Schedule, at time.Time) {
	e.actions.Record(s.DeploymentID, EventScheduleActionSkipped, map[string]any{
		"trigger": TriggerSchedule, "schedule_id": s.ID, "scheduled_at": at.UTC().Format(time.RFC3339),
		"action": s.Action, "level": s.SleepLevel, "reason_code": ReasonWakeLanding,
	})
}
