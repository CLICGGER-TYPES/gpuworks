package app

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// pendingScheduleSleepEventPage bounds the timeline events inspected when a
// new leadership term reconstructs held-back scheduled sleeps (GWKS-1041).
const pendingScheduleSleepEventPage = 100

// PendingScheduledSleeps derives, for a newly started leadership term, which
// claimed sleep occurrences within catchUp still have awake or waking replicas
// that were held back (SLEEP_WAKE_IN_FLIGHT) before the previous term ended.
//
// Each sleep order writes AUTO_SLEEP in the same store transaction
// (store.WriteSleepOrder):
//   - An AUTO_SLEEP for (schedule_id, scheduled_at) with no instances means the
//     whole deployment was put to sleep; nothing remains.
//   - One or more AUTO_SLEEP entries with instances list the replicas already
//     slept for this occurrence; any live replica with Intent == 0 not in that
//     union is still owed this occurrence.
//   - No AUTO_SLEEP, no SCHEDULE_ACTION_SKIPPED, and no SCHEDULE_ACTION_FAILED
//     for a claimed occurrence within catchUp means every replica was held back
//     (when awake/waking replicas exist); the whole deployment is still owed.
//   - A SCHEDULE_ACTION_SKIPPED or SCHEDULE_ACTION_FAILED for the occurrence,
//     or a newer claimed wake schedule on the same deployment, ends it.
func (a *automationAdapter) PendingScheduledSleeps(schedules []automation.Schedule, now time.Time, catchUp time.Duration) ([]automation.PendingScheduledSleep, error) {
	codes := []string{store.EventAutoSleep, automation.EventScheduleActionSkipped, automation.EventScheduleActionFailed}
	var out []automation.PendingScheduledSleep
	for _, s := range schedules {
		if s.Action != store.ScheduleActionSleep || s.LastFiredAt.IsZero() {
			continue
		}
		latest, ok := s.LatestOccurrence(now)
		if !ok || !s.LastFiredAt.Equal(latest) {
			continue
		}
		if age := now.Sub(latest); age < 0 || age > catchUp {
			continue
		}
		if supersededByWakeSchedule(schedules, s.DeploymentID, latest) {
			continue
		}
		dep, err := a.store.GetDeployment(s.DeploymentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if dep.State != store.DeployActive || !dep.Sleepable {
			continue
		}
		insts, err := a.store.InstancesForDeployment(dep.ID)
		if err != nil {
			return nil, err
		}
		var unslept []string
		for i := range insts {
			if store.HoldsSleepIntent(&insts[i]) && planning.InstanceSleepIntent(&insts[i]) == 0 {
				unslept = append(unslept, insts[i].UUID)
			}
		}
		if len(unslept) == 0 {
			continue
		}
		events, err := a.store.DeploymentEventsByCode(dep.ID, codes, pendingScheduleSleepEventPage)
		if err != nil {
			return nil, err
		}
		scheduledAt := latest.UTC().Format(time.RFC3339)
		var sawAutoSleep, wholeSlept, terminated bool
		slept := map[string]bool{}
		for _, ev := range events {
			var p struct {
				Trigger     string   `json:"trigger"`
				ScheduleID  uint     `json:"schedule_id"`
				ScheduledAt string   `json:"scheduled_at"`
				Instances   []string `json:"instances"`
			}
			if json.Unmarshal([]byte(ev.Data), &p) != nil {
				continue
			}
			if p.Trigger != automation.TriggerSchedule || p.ScheduleID != s.ID || p.ScheduledAt != scheduledAt {
				continue
			}
			switch ev.Code {
			case automation.EventScheduleActionSkipped, automation.EventScheduleActionFailed:
				terminated = true
			case store.EventAutoSleep:
				sawAutoSleep = true
				if len(p.Instances) == 0 {
					wholeSlept = true
				} else {
					for _, uuid := range p.Instances {
						slept[uuid] = true
					}
				}
			}
		}
		if terminated || wholeSlept {
			continue
		}
		if !sawAutoSleep {
			out = append(out, automation.PendingScheduledSleep{ScheduleID: s.ID, At: latest})
			continue
		}
		var remaining []string
		for _, uuid := range unslept {
			if !slept[uuid] {
				remaining = append(remaining, uuid)
			}
		}
		if len(remaining) == 0 {
			continue
		}
		slices.Sort(remaining)
		out = append(out, automation.PendingScheduledSleep{ScheduleID: s.ID, At: latest, Instances: remaining})
	}
	return out, nil
}

// supersededByWakeSchedule reports whether an enabled wake schedule for the
// same deployment has already claimed an occurrence strictly after at.
func supersededByWakeSchedule(schedules []automation.Schedule, deploymentID uint, at time.Time) bool {
	for _, other := range schedules {
		if other.DeploymentID == deploymentID && other.Action == store.ScheduleActionWake && other.LastFiredAt.After(at) {
			return true
		}
	}
	return false
}
