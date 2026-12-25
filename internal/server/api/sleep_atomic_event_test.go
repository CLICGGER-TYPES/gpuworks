package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

func rejectAPIEventCode(t *testing.T, st *store.Store, code string) func() {
	t.Helper()
	name := "reject_api_event_" + code
	sql := "CREATE TRIGGER " + name + " BEFORE INSERT ON instance_events WHEN NEW.code = '" + code + "' BEGIN SELECT RAISE(ABORT, 'injected event write failure'); END;"
	if err := st.DB().Exec(sql).Error; err != nil {
		t.Fatalf("install trigger %s: %v", name, err)
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		if err := st.DB().Exec("DROP TRIGGER IF EXISTS " + name).Error; err != nil {
			t.Fatalf("drop trigger %s: %v", name, err)
		}
	}
	t.Cleanup(drop)
	return drop
}

// An operator's sleep order (held or wake_on_request) and its SLEEP_ORDERED
// entry are written in one transaction: if SLEEP_ORDERED cannot be inserted,
// the HTTP call fails and the sleep order rolls back, so a deployment that was
// previously preempted can never be left sleeping under an operator's command
// while the timeline still shows the older AUTO_SLEEP preempt.
func TestOperatorSleepRollsBackWhenSleepOrderedInsertFails(t *testing.T) {
	f := newSleepFixture(t)
	dep := f.deployment(t, &store.Deployment{Name: "op-atomic", ServedName: "op-atomic", Engine: "vllm", Sleepable: true})
	f.instance(t, dep, "op-0", 0)
	dep = f.sharing(t, dep, yieldpolicy.TimeSlice)

	// Simulate an earlier preemption on the timeline before the operator takes over.
	f.st.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindAutomation, automation.EventAutoSleep, map[string]any{
		"trigger": automation.TriggerPreempt, "reason": "rank", "for_deployment": uint(99), "instances": []string{"op-0"},
	})

	drop := rejectAPIEventCode(t, f.st, store.EventSleepOrdered)
	status, _ := f.call(t, f.h.sleepDeployment, "/api/v1/deployments/x/sleep?level=1&wake_on_request=true", dep.ID)
	if status != http.StatusInternalServerError {
		t.Fatalf("sleepDeployment when SLEEP_ORDERED fails = %d, want 500", status)
	}
	if intent := sleepIntent(t, f.st, "op-0"); intent != 0 {
		t.Fatalf("op-0 sleep intent = %d after rollback, want 0", intent)
	}
	if got, _ := f.st.GetDeployment(dep.ID); got.DesiredSleep != 0 {
		t.Fatalf("deployment desired_sleep = %d after rollback, want 0", got.DesiredSleep)
	}

	// Replica-scoped sleep also rolls back when SLEEP_ORDERED fails.
	if rec := instanceRequest(f.h.sleepInstance, "op-0", "?level=1&wake_on_request=true"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("sleepInstance when SLEEP_ORDERED fails = %d, want 500", rec.Code)
	}
	if intent := sleepIntent(t, f.st, "op-0"); intent != 0 {
		t.Fatalf("op-0 sleep intent = %d after replica rollback, want 0", intent)
	}

	// Once writable, sleep and SLEEP_ORDERED commit atomically, superseding
	// the older AUTO_SLEEP preempt on LatestDeploymentEvent readback.
	drop()
	status, _ = f.call(t, f.h.sleepDeployment, "/api/v1/deployments/x/sleep?level=1&wake_on_request=true", dep.ID)
	if status != http.StatusOK {
		t.Fatalf("sleepDeployment after dropping trigger = %d, want 200", status)
	}
	if intent := sleepIntent(t, f.st, "op-0"); intent != 1 {
		t.Fatalf("op-0 sleep intent = %d, want 1", intent)
	}
	ev, found, err := f.st.LatestDeploymentEvent(dep.ID, store.ResidencyOrderEventCodes())
	if err != nil || !found || ev.Code != store.EventSleepOrdered {
		t.Fatalf("LatestDeploymentEvent = %+v found=%v err=%v, want SLEEP_ORDERED", ev, found, err)
	}
}

// An operator's yielding wake writes the occupant's sleep order and
// YIELDED_FOR_WAKE in one transaction: if YIELDED_FOR_WAKE cannot be inserted,
// the occupant stays awake and the request fails.
func TestYieldingWakeRollsBackOccupantSleepWhenYieldedForWakeFails(t *testing.T) {
	f := newWakeWaitFixture(t, true)
	f.sharing(t, f.newcomer, yieldpolicy.TimeSlice)

	drop := rejectAPIEventCode(t, f.st, store.EventYieldedForWake)
	status, _ := f.deploymentCall(t, f.sleeper.ID, "?yield=true")
	if status != http.StatusInternalServerError {
		t.Fatalf("wake?yield=true when YIELDED_FOR_WAKE fails = %d, want 500", status)
	}
	if intent := sleepIntent(t, f.st, "newcomer-1"); intent != 0 {
		t.Fatalf("newcomer-1 sleep intent = %d after rollback, want 0", intent)
	}
	if evs, _ := f.st.DeploymentEventsByCode(f.newcomer.ID, []string{store.EventYieldedForWake}, 10); len(evs) != 0 {
		t.Fatalf("YIELDED_FOR_WAKE rows = %+v after rollback, want none", evs)
	}

	drop()
	status, _ = f.deploymentCall(t, f.sleeper.ID, "?yield=true")
	if status != http.StatusAccepted {
		t.Fatalf("wake?yield=true after dropping trigger = %d, want 202", status)
	}
	if intent := sleepIntent(t, f.st, "newcomer-1"); intent != 1 {
		t.Fatalf("newcomer-1 sleep intent = %d, want 1", intent)
	}
	ev, found, err := f.st.LatestDeploymentEvent(f.newcomer.ID, store.ResidencyOrderEventCodes())
	if err != nil || !found || ev.Code != store.EventYieldedForWake {
		t.Fatalf("LatestDeploymentEvent = %+v found=%v err=%v, want YIELDED_FOR_WAKE", ev, found, err)
	}
}
