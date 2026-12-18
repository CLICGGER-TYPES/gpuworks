package app

import (
	"context"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/pdverify"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func rejectEventCodeTrigger(t *testing.T, st *store.Store, code string) func() {
	t.Helper()
	name := "reject_app_event_" + code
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

// A preempting yield writes the sleep order and AUTO_SLEEP (trigger: preempt)
// in one transaction: when inserting AUTO_SLEEP fails, the sleep is rolled
// back and the error is returned, so a new term's Preempted() readback never
// faces a sleeping deployment whose preemption record went missing. When it
// commits, a fresh residencyAdapter immediately reads the preemption back.
func TestResidencyYieldRollsBackWhenAutoSleepFailsAndRestoresOnCommit(t *testing.T) {
	res, _, st, dep, other := residencyFixture(t)
	params := map[string]any{
		"trigger":        automation.TriggerPreempt,
		"reason":         "rank",
		"for_deployment": dep.ID,
		"instances":      []string{"batch-1"},
		"abort":          true,
	}

	drop := rejectEventCodeTrigger(t, st, store.EventAutoSleep)
	if _, err := res.Yield(other.ID, []string{"batch-1"}, true, params); err == nil {
		t.Fatal("Yield succeeded when AUTO_SLEEP insert failed")
	}
	if got := intentOf(t, st, "batch-1"); got != 0 {
		t.Fatalf("batch-1 sleep intent = %d after failed Yield, want 0 (rolled back)", got)
	}
	fresh := &residencyAdapter{store: st, orders: res.orders, now: time.Now}
	if got, err := fresh.Preempted(); err != nil || len(got) != 0 {
		t.Fatalf("fresh term Preempted() after rolled-back Yield = %+v err=%v, want none", got, err)
	}

	// Drop the trigger: sleep + AUTO_SLEEP commit atomically and a fresh term
	// immediately reads back the preemption.
	drop()
	if _, err := res.Yield(other.ID, []string{"batch-1"}, true, params); err != nil {
		t.Fatalf("Yield after dropping trigger: %v", err)
	}
	if got := intentOf(t, st, "batch-1"); got == 0 {
		t.Fatal("batch-1 not ordered to sleep after Yield committed")
	}
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "batch-1", State: proto.InstRunning, SleepLevel: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := fresh.Preempted()
	if err != nil || len(got) != 1 || got[0].DeploymentID != other.ID || got[0].For != dep.ID {
		t.Fatalf("fresh term Preempted() after commit = %+v err=%v, want deployment %d for %d", got, err, other.ID, dep.ID)
	}
}

// A scheduled sleep writes the sleep order and AUTO_SLEEP in one transaction:
// if AUTO_SLEEP cannot be written, neither deployments.desired_sleep nor the
// instance's sleep intent changes.
func TestScheduledSleepRollsBackWhenAutoSleepFails(t *testing.T) {
	adapter, st, dep := automationFixture(t)
	params := map[string]any{
		"trigger":      automation.TriggerSchedule,
		"schedule_id":  uint(7),
		"scheduled_at": time.Now().UTC().Format(time.RFC3339),
		"level":        2,
	}

	drop := rejectEventCodeTrigger(t, st, store.EventAutoSleep)
	if _, err := adapter.Sleep(dep.ID, 2, true, nil, params); err == nil {
		t.Fatal("Sleep succeeded when AUTO_SLEEP insert failed")
	}
	if got, _ := st.GetDeployment(dep.ID); got.DesiredSleep != 0 {
		t.Fatalf("deployment desired_sleep = %d after rollback, want 0", got.DesiredSleep)
	}
	if got := intentOf(t, st, "auto-1"); got != 0 {
		t.Fatalf("auto-1 intent = %d after rollback, want 0", got)
	}

	drop()
	if _, err := adapter.Sleep(dep.ID, 2, true, nil, params); err != nil {
		t.Fatalf("Sleep after dropping trigger: %v", err)
	}
	if got := intentOf(t, st, "auto-1"); got != 2 {
		t.Fatalf("auto-1 intent = %d, want 2", got)
	}
	if rows, err := st.DeploymentEventsByCode(dep.ID, []string{store.EventAutoSleep}, 10); err != nil || len(rows) != 1 {
		t.Fatalf("AUTO_SLEEP rows = %+v err=%v, want 1", rows, err)
	}
}

// PD verification conclusions propagate write errors instead of silently
// dropping them, and Pending surfaces DB read errors instead of treating an
// unreadable timeline as "never verified".
func TestPDVerifyRecordPropagatesErrorsAndPendingSurfacesReadErrors(t *testing.T) {
	st, _ := pdVerifyFixture(t, "atomic")
	adapter := &pdVerifyAdapter{store: st}

	drop := rejectEventCodeTrigger(t, st, pdverify.EventVerified)
	if err := adapter.Record("prefill-atomic", pdverify.EventVerified, map[string]any{"transport": pdverify.TransportLocal}); err == nil {
		t.Fatal("Record succeeded when PD_HANDOFF_VERIFIED insert failed")
	}
	// Still pending because the conclusion failed to persist.
	pending, err := adapter.Pending(context.Background())
	if err != nil || len(pending) != 1 || pending[0].PrefillUUID != "prefill-atomic" {
		t.Fatalf("Pending after failed Record = %+v err=%v, want prefill-atomic", pending, err)
	}

	drop()
	if err := adapter.Record("prefill-atomic", pdverify.EventVerified, map[string]any{"transport": pdverify.TransportLocal}); err != nil {
		t.Fatalf("Record after dropping trigger: %v", err)
	}
	// A fresh adapter (new term) sees the conclusion and skips re-probing.
	fresh := &pdVerifyAdapter{store: st}
	pending, err = fresh.Pending(context.Background())
	if err != nil || len(pending) != 0 {
		t.Fatalf("fresh Pending after Record commit = %+v err=%v, want none", pending, err)
	}

	// If instance_events cannot be read, Pending returns an error instead of
	// falsely reporting the instance as never verified.
	if err := st.DB().Migrator().DropTable(&store.InstanceEvent{}); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Pending(context.Background()); err == nil {
		t.Fatal("Pending succeeded when instance_events table was missing; want read error")
	}
}
