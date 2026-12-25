package controller

import (
	"context"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// tenantController is a controller over a deployment of tenant 2 asking for
// replicas, with a platform that counts the reservations it is asked for.
func tenantController(t *testing.T, name string, replicas int) (*Controller, *store.Store, *store.Deployment, *store.Node, *recordingInferenceNodeHandler) {
	t.Helper()
	st, hub, nodes, model := poolFixture(t, name, 1, 4)
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	owner, err := st.InTenant(2).CreateLocalUser("tess", "", "tenant-two-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createTestDeploymentWithRequirements(t, st, &store.Deployment{
		TenantID: 2, OwnerAccountID: owner.ID, Name: model.Name, ModelID: model.ID, NodeID: nodes[0].ID, ServedName: model.Name, Engine: "vllm",
		Placement: `{"tp":1}`, QuickParams: `{"max_model_len":512}`, Replicas: replicas, PlacementStrategy: store.PlacementSpread,
	}, map[string][]string{"gpuworks.ai/node": {nodes[0].UUID}})
	if err != nil {
		t.Fatal(err)
	}
	handler := &recordingInferenceNodeHandler{cloud: true}
	c := New(st, hub, nil)
	c.Configure(WithLaunchGates(LaunchGates{InferenceNode: handler}))
	return c, st, dep, nodes[0], handler
}

// A disabled tenant's replicas wait with tenant_disabled (ADR 0100 decision
// 5): nothing is reserved on the platform or written, and a replica lost
// while it is disabled is not replaced; the replica that runs keeps running
// untouched. Enabling the tenant queues its deployments at once, and the
// waiting replicas are placed.
//
//	go test -tags tenantguard -run 'TestADisabledTenantsReplicasWait|TestEnablingATenantQueuesItsDeployments' ./internal/server/controller/
func TestADisabledTenantsReplicasWait(t *testing.T) {
	c, st, dep, node, handler := tenantController(t, "tenant_disabled_wait", 1)
	reconcileTimes(t, c, dep, 2)
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(insts) != 1 {
		t.Fatalf("instances while enabled = %+v, %v", insts, err)
	}
	running := insts[0]
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: running.UUID, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	// More replicas are refused at the write; a replica the deployment
	// already asked for (here, by a count raised before the disable) waits.
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("replicas", 2).Error; err != nil {
		t.Fatal(err)
	}
	creates := len(handler.creates)
	reconcileTimes(t, c, dep, 3)
	after, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(after) != 1 || after[0].UUID != running.UUID || after[0].State != proto.InstRunning || after[0].DesiredStateJSON != running.DesiredStateJSON {
		t.Fatalf("instances while disabled = %+v, %v; want the running one untouched and no other", after, err)
	}
	if want := `{"scheduler":{"code":"tenant_disabled"}}`; lastSchedule(t, st, dep) != want {
		t.Fatalf("refusal = %s, want %s", lastSchedule(t, st, dep), want)
	}
	if len(handler.creates) != creates {
		t.Fatalf("the platform was asked to reserve %d more times while the tenant was disabled", len(handler.creates)-creates)
	}

	// The running replica is lost (its node failed): it is not replaced.
	if err := st.DB().Where("uuid = ?", running.UUID).Delete(&store.Instance{}).Error; err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	if got := replicaNodes(t, st, dep.ID); len(got) != 0 {
		t.Fatalf("replicas after the loss = %v, want none placed while the tenant is disabled", got)
	}

	if _, err := st.EnableTenant(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 3)
	if got := replicaNodes(t, st, dep.ID); got[node.ID] != 2 {
		t.Fatalf("replicas after the enable = %v, want 2", got)
	}
}

// Enabling a tenant queues each of its deployments once, at once; a
// disable or another tenant's state queues none of them.
func TestEnablingATenantQueuesItsDeployments(t *testing.T) {
	c, _, dep, _, _ := tenantController(t, "tenant_enable_queue", 1)
	queued := func(ev bus.Event) bool {
		t.Helper()
		c.q.mu.Lock()
		c.q.pending = map[string]time.Time{}
		c.q.mu.Unlock()
		c.onEvent(ev)
		c.q.mu.Lock()
		defer c.q.mu.Unlock()
		at, ok := c.q.pending[depKey(dep.ID)]
		return ok && time.Until(at) < time.Minute/2
	}
	if !queued(bus.Event{Topic: store.TenantStateTopic, Key: "2", Reason: string(store.TenantStateEnabled)}) {
		t.Fatal("enabling tenant 2 did not queue its deployment")
	}
	if queued(bus.Event{Topic: store.TenantStateTopic, Key: "2", Reason: string(store.TenantStateDisabled)}) {
		t.Fatal("disabling tenant 2 queued its deployment")
	}
	if queued(bus.Event{Topic: store.TenantStateTopic, Key: "3", Reason: string(store.TenantStateEnabled)}) {
		t.Fatal("enabling tenant 3 queued tenant 2's deployment")
	}
}

// A rolling restart already under way when the tenant is disabled drains no
// replica: its replacement could not be placed, so the running one stays and
// the roll waits with tenant_disabled. Once the tenant is enabled, the roll
// goes on.
//
//	go test -tags tenantguard -run 'TestARollingRestartWaitsWhileTheTenantIsDisabled' ./internal/server/controller/
func TestARollingRestartWaitsWhileTheTenantIsDisabled(t *testing.T) {
	c, st, dep, _, _ := tenantController(t, "tenant_disabled_roll", 1)
	reconcileTimes(t, c, dep, 2)
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(insts) != 1 {
		t.Fatalf("instances = %+v, %v", insts, err)
	}
	running := insts[0].UUID
	if err := st.SetInstanceState(running, proto.InstRunning, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", running).Update("created_at", time.Now().UTC().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	c.Configure(WithInstanceViews(fakeDrainProbe{}, nil))
	if err := st.RequestRollingRestart(dep.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 3)
	after, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(after) != 1 || after[0].UUID != running || after[0].State != proto.InstRunning {
		t.Fatalf("instances while disabled = %v, %v; want the running one untouched", statesOf(after), err)
	}
	if want := `{"scheduler":{"code":"tenant_disabled"}}`; lastSchedule(t, st, dep) != want {
		t.Fatalf("refusal = %s, want %s", lastSchedule(t, st, dep), want)
	}
	if got, _ := st.GetDeployment(dep.ID); got.RestartRequestedAt == nil {
		t.Fatal("the restart request was dropped while the tenant was disabled")
	}

	if _, err := st.EnableTenant(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	if got := statesOf(mustInstances(t, st, dep.ID)); got[proto.InstDraining] != 1 {
		t.Fatalf("after the enable = %v, want the roll to drain the replica", got)
	}
}

func mustInstances(t *testing.T, st *store.Store, depID uint) []store.Instance {
	t.Helper()
	insts, err := st.InstancesForDeployment(depID)
	if err != nil {
		t.Fatal(err)
	}
	return insts
}

// A change of a disabled tenant's partition (here the VRAM limit, saved
// with apply none) does not tear its running instance down: the new
// generation could not be placed. It waits with tenant_disabled and is
// replaced once the tenant is enabled.
//
//	go test -tags tenantguard -run 'TestADisabledTenantsPartitionChangeKeepsItsInstance' ./internal/server/controller/
func TestADisabledTenantsPartitionChangeKeepsItsInstance(t *testing.T) {
	c, st, dep, _, _ := tenantController(t, "tenant_disabled_reshape", 1)
	reconcileTimes(t, c, dep, 2)
	insts := mustInstances(t, st, dep.ID)
	if len(insts) != 1 {
		t.Fatalf("instances = %v", statesOf(insts))
	}
	running := insts[0].UUID
	if err := st.SetInstanceState(running, proto.InstRunning, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("VRAMLimitBytes", int64(8<<30)).Error; err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 3)
	if got := mustInstances(t, st, dep.ID); len(got) != 1 || got[0].UUID != running || got[0].State != proto.InstRunning {
		t.Fatalf("instances while disabled = %v; want the running one untouched", statesOf(got))
	}
	if want := `{"scheduler":{"code":"tenant_disabled"}}`; lastSchedule(t, st, dep) != want {
		t.Fatalf("refusal = %s, want %s", lastSchedule(t, st, dep), want)
	}
	if _, err := st.EnableTenant(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	if got := statesOf(mustInstances(t, st, dep.ID)); got[proto.InstRunning] != 0 {
		t.Fatalf("after the enable = %v, want the old generation torn down", got)
	}
}

// A disable this member's snapshot has not read yet still stops a rolling
// restart from draining: the drain reads the tenant's row.
//
//	go test -tags tenantguard -run 'TestARollingRestartsDrainReadsTheTenantsRow' ./internal/server/controller/
func TestARollingRestartsDrainReadsTheTenantsRow(t *testing.T) {
	c, st, dep, _, _ := tenantController(t, "tenant_disabled_roll_row", 1)
	reconcileTimes(t, c, dep, 2)
	running := mustInstances(t, st, dep.ID)[0].UUID
	if err := st.SetInstanceState(running, proto.InstRunning, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", running).Update("created_at", time.Now().UTC().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	c.Configure(WithInstanceViews(fakeDrainProbe{}, nil))
	if err := st.RequestRollingRestart(dep.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := st.LoadTenantStates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`UPDATE tenants SET disabled_at = ?, disable_reason = ? WHERE id = 2`, time.Now().UTC(), store.LockReasonAdmin).Error; err != nil {
		t.Fatal(err)
	}
	if st.TenantRefusal(2) != nil {
		t.Fatal("the snapshot already saw the disable; the test proves nothing")
	}
	reconcileTimes(t, c, dep, 2)
	if got := mustInstances(t, st, dep.ID); len(got) != 1 || got[0].State != proto.InstRunning {
		t.Fatalf("instances = %v, want the running one kept", statesOf(got))
	}
}

// While a disabled tenant's partition change is pending (its old generation
// keeps running), a scale-down is still a reducing write: the replica it
// removes drains and frees its cards, and the one kept keeps running.
//
//	go test -tags tenantguard -run 'TestADisabledTenantsScaleDownDrainsWhileAPartitionChangeWaits' ./internal/server/controller/
func TestADisabledTenantsScaleDownDrainsWhileAPartitionChangeWaits(t *testing.T) {
	c, st, dep, _, _ := tenantController(t, "tenant_disabled_shrink", 2)
	reconcileTimes(t, c, dep, 3)
	insts := mustInstances(t, st, dep.ID)
	if len(insts) != 2 {
		t.Fatalf("instances = %v", statesOf(insts))
	}
	for _, inst := range insts {
		if err := st.SetInstanceState(inst.UUID, proto.InstRunning, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("VRAMLimitBytes", int64(8<<30)).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 2, 1, nil); err != nil {
		t.Fatalf("a scale-down of a disabled tenant = %v, want it served", err)
	}
	reconcileTimes(t, c, dep, 2)
	got := statesOf(mustInstances(t, st, dep.ID))
	if got[proto.InstRunning] != 1 || got[proto.InstDraining]+got[proto.InstRemoving] != 1 {
		t.Fatalf("instances after the scale-down = %v, want one running and one leaving", got)
	}
}
