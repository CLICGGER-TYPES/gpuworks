package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// moveToDisabledTenant moves dep and its instances to tenant 2 and disables
// that tenant.
func moveToDisabledTenant(t *testing.T, st *store.Store, dep *store.Deployment) {
	t.Helper()
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"deployments", "instances"} {
		column := "id"
		if table == "instances" {
			column = "deployment_id"
		}
		if err := st.DB().Exec("UPDATE "+table+" SET tenant_id = 2 WHERE "+column+" = ?", dep.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	dep.TenantID = 2
	if _, err := st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
}

func isTenantDisabled(err error) bool {
	var coded interface{ Code() string }
	return errors.As(err, &coded) && coded.Code() == messages.ErrorTenantDisabled
}

// The automation starts no new work for a disabled tenant (ADR 0100
// decision 5): a schedule's added replicas, a PD role's added units and a
// wake are refused with TENANT_DISABLED, the code its failure event
// carries, and leave the deployment as it was; a waiting wake wakes nothing
// and keeps waiting; a schedule that removes a PD role's units is still
// served.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTheAutomationStartsNoNewWorkForADisabledTenant' ./internal/server/app/
func TestTheAutomationStartsNoNewWorkForADisabledTenant(t *testing.T) {
	t.Run("replicas", func(t *testing.T) {
		adapter, st, dep := automationFixture(t)
		moveToDisabledTenant(t, st, dep)
		adapter.scale = planning.Scaling{Store: st, Resolve: network.New(st, network.StoreCatalog{Store: st}).Resolve}.ScaleScheduled
		if err := adapter.ScaleReplicas(dep.ID, "", 3); !isTenantDisabled(err) {
			t.Fatalf("more replicas = %v, want TENANT_DISABLED", err)
		}
		if got, _ := st.GetDeployment(dep.ID); got.Replicas != 1 {
			t.Fatalf("replicas = %d after a refused order, want 1", got.Replicas)
		}
		// Through the evaluator, from the stored schedule: the refusal is
		// SCHEDULE_ACTION_FAILED with the reason's code.
		past := time.Now().Add(-time.Minute).In(time.Local)
		order := store.LifecycleSchedule{DeploymentID: dep.ID, Action: store.ScheduleActionReplicas, Weekdays: automation.AllWeekdays, Minute: past.Hour()*60 + past.Minute(), Replicas: 2, Enabled: true}
		if err := st.CreateLifecycleSchedule(&order); err != nil {
			t.Fatal(err)
		}
		if err := st.DB().Model(&store.LifecycleSchedule{}).Where("id = ?", order.ID).Update("last_fired_at", time.Now().Add(-2*time.Hour).UTC()).Error; err != nil {
			t.Fatal(err)
		}
		automation.New(adapter, adapter, adapter.log).Tick()
		events, err := st.DeploymentEvents(dep.ID, 20)
		if err != nil {
			t.Fatal(err)
		}
		var failed map[string]any
		for _, ev := range events {
			if ev.Code == automation.EventScheduleActionFailed {
				_ = json.Unmarshal([]byte(ev.Data), &failed)
			}
		}
		if failed["reason_code"] != messages.ErrorTenantDisabled || failed["action"] != "replicas" {
			t.Fatalf("SCHEDULE_ACTION_FAILED = %v, want reason_code %s", failed, messages.ErrorTenantDisabled)
		}
		if got, _ := st.GetDeployment(dep.ID); got.Replicas != 1 {
			t.Fatalf("replicas = %d after the schedule fired, want 1", got.Replicas)
		}
	})
	t.Run("PD units", func(t *testing.T) {
		adapter, st, dep := pdAutomationFixture(t)
		moveToDisabledTenant(t, st, dep)
		if err := adapter.ScaleReplicas(dep.ID, "prefill", 2); !isTenantDisabled(err) {
			t.Fatalf("more prefill units = %v, want TENANT_DISABLED", err)
		}
		if prefill, decode := pdUnitCounts(t, st, dep.ID); prefill != 1 || decode != 1 {
			t.Fatalf("units = %d prefill %d decode after a refused order, want 1 and 1", prefill, decode)
		}
		if err := adapter.ScaleReplicas(dep.ID, "prefill", 0); err != nil {
			t.Fatalf("fewer prefill units = %v, want it served", err)
		}
		if prefill, _ := pdUnitCounts(t, st, dep.ID); prefill != 0 {
			t.Fatalf("prefill units = %d, want 0", prefill)
		}
	})
	t.Run("wake", func(t *testing.T) {
		adapter, st, dep := automationFixture(t)
		if err := st.SetDeploymentSleep(dep.ID, 1); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "auto-1", State: proto.InstRunning, SleepLevel: 1}); err != nil {
			t.Fatal(err)
		}
		moveToDisabledTenant(t, st, dep)
		if _, err := adapter.Wake(dep.ID, true, nil); !isTenantDisabled(err) {
			t.Fatalf("wake = %v, want TENANT_DISABLED", err)
		}
		if intentOf(t, st, "auto-1") == 0 {
			t.Fatal("the refused wake cleared the sleep intent")
		}
		// A waiting wake is not a failure each pass: it wakes nothing and
		// the wait goes on.
		if woken, err := adapter.WakeWaiting(dep.ID, []string{"auto-1"}, nil); err != nil || len(woken) != 0 {
			t.Fatalf("a waiting wake = %v %v, want nothing woken and no error", woken, err)
		}
		if intentOf(t, st, "auto-1") == 0 {
			t.Fatal("the waiting wake cleared the sleep intent")
		}
	})
}
