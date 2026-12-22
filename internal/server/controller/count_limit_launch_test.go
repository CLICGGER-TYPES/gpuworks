package controller

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// countedController is a controller whose launches pass a real counter
// reading the store, under limits a test changes, with a platform that
// counts the reservations it is asked for.
func countedController(t *testing.T, name string, replicas int, limits ...countlimit.Limit) (c *Controller, st *store.Store, dep *store.Deployment, node *store.Node, set func(...countlimit.Limit), counter *countlimit.Counter, handler *recordingInferenceNodeHandler) {
	t.Helper()
	st, hub, nodes, model := poolFixture(t, name, 1, 4)
	dep = poolDeployment(t, st, model, nodes[0].ID, replicas, store.PlacementSpread, map[string][]string{"gpuworks.ai/node": {nodes[0].UUID}})
	var in atomic.Pointer[countlimit.Limits]
	set = func(rows ...countlimit.Limit) { in.Store(countlimit.NewLimits(rows)) }
	set(limits...)
	counter = countlimit.New(countlimit.Config{Limits: in.Load, Read: func(context.Context) (map[uint]countlimit.Usage, error) { return planning.CountLimitUsage(st) }})
	handler = &recordingInferenceNodeHandler{cloud: true}
	c = New(st, hub, nil)
	c.Configure(WithLaunchGates(LaunchGates{InferenceNode: handler, Counts: counter}))
	return c, st, dep, nodes[0], set, counter, handler
}

func reconcileTimes(t *testing.T, c *Controller, dep *store.Deployment, n int) {
	t.Helper()
	for range n {
		if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func lastSchedule(t *testing.T, st *store.Store, dep *store.Deployment) string {
	t.Helper()
	events := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable)
	if len(events) == 0 {
		return ""
	}
	raw, _ := json.Marshal(events[len(events)-1])
	return string(raw)
}

// Replicas past the tenant's cards limit wait with count_limit_reached and
// the figures, reserve nothing on the platform and write nothing; the
// replicas under it start. The launches let through in one pass count
// before any read sees their rows.
//
//	go test -tags tenantguard -run 'TestReplicasPastACountLimit|TestALoweredCountLimit|TestALaunchWaitsForTheFirstRead|TestADeploymentsLimitDoesNotHoldALaunch|TestAnUnlimitedTenant' ./internal/server/controller/
func TestReplicasPastACountLimitWait(t *testing.T) {
	c, st, dep, node, _, counter, handler := countedController(t, "count_limit_wait", 3, countlimit.Limit{Tenant: 1, Dimension: countlimit.Cards, Max: 2})
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 4)
	if got := replicaNodes(t, st, dep.ID); got[node.ID] != 2 {
		t.Fatalf("replicas = %v under a limit of 2 cards (1 each)", got)
	}
	want := `{"scheduler":{"code":"count_limit_reached","params":{"asked":1,"dimension":"cards","level":"tenant","limit":2,"used":2}}}`
	if got := lastSchedule(t, st, dep); got != want {
		t.Fatalf("refusal = %s, want %s", got, want)
	}
	if len(handler.creates) != 2 {
		t.Fatalf("the platform was asked to reserve %d times, want only the 2 admitted launches", len(handler.creates))
	}
	// A read that sees the rows takes over from the pending count.
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	if got := replicaNodes(t, st, dep.ID); got[node.ID] != 2 {
		t.Fatalf("replicas after a read = %v", got)
	}
}

// Lowering a limit below what runs stops nothing: the running replicas
// keep running and their desired state is unchanged; only a replica that
// is not running yet waits. Raising it starts the waiting one.
func TestALoweredCountLimitStopsNothing(t *testing.T) {
	c, st, dep, node, set, counter, _ := countedController(t, "count_limit_lowered", 2, countlimit.Limit{Tenant: 1, Dimension: countlimit.Cards, Max: 1})
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(insts) != 1 {
		t.Fatalf("instances = %+v, %v", insts, err)
	}
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: insts[0].UUID, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	set(countlimit.Limit{Tenant: 1, Dimension: countlimit.Cards, Max: 0}, countlimit.Limit{Tenant: 1, Dimension: countlimit.GPUMemoryMiB, Max: 1})
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 3)
	after, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(after) != 1 || after[0].UUID != insts[0].UUID || after[0].State != proto.InstRunning || after[0].DesiredStateJSON != insts[0].DesiredStateJSON {
		t.Fatalf("after lowering the limit = %+v, %v; want the running replica untouched", after, err)
	}
	if view, _ := counter.View(1); len(view) != 2 || view[0].OverBy != 1 {
		t.Fatalf("view = %+v, want the cards limit 1 over", view)
	}
	set(countlimit.Limit{Tenant: 1, Dimension: countlimit.Cards, Max: 2})
	reconcileTimes(t, c, dep, 2)
	if got := replicaNodes(t, st, dep.ID); got[node.ID] != 2 {
		t.Fatalf("replicas after raising the limit = %v", got)
	}
}

// While a limit a launch counts against is in force and the usage was
// never read, a launch waits and records nothing: it is not judged on
// nothing.
func TestALaunchWaitsForTheFirstRead(t *testing.T) {
	c, st, dep, _, _, counter, handler := countedController(t, "count_limit_first_read", 1, countlimit.Limit{Tenant: 1, Dimension: countlimit.Cards, Max: 9})
	reconcileTimes(t, c, dep, 2)
	if insts, _ := st.InstancesForDeployment(dep.ID); len(insts) != 0 || len(handler.creates) != 0 || lastSchedule(t, st, dep) != "" {
		t.Fatalf("before the first read: %d instances, %d reservations, refusal %s", len(insts), len(handler.creates), lastSchedule(t, st, dep))
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	if insts, _ := st.InstancesForDeployment(dep.ID); len(insts) != 1 {
		t.Fatalf("after the first read: %d instances", len(insts))
	}
}

// A tenant limited only on deployments launches without waiting for the
// usage: a launch never counts deployments.
func TestADeploymentsLimitDoesNotHoldALaunch(t *testing.T) {
	c, st, dep, _, _, counter, _ := countedController(t, "count_limit_deployments_only", 2, countlimit.Limit{Tenant: 1, Dimension: countlimit.Deployments, Max: 1})
	reconcileTimes(t, c, dep, 3)
	if insts, _ := st.InstancesForDeployment(dep.ID); len(insts) != 2 || counter.Ready() || lastSchedule(t, st, dep) != "" {
		t.Fatalf("instances %d, read %v, refusal %s; want both replicas launched with nothing read", len(insts), counter.Ready(), lastSchedule(t, st, dep))
	}
}

// Another tenant's limit never binds this one's launches, and a tenant
// without a limit is never read for.
func TestAnUnlimitedTenantLaunchesFreely(t *testing.T) {
	c, st, dep, node, _, counter, _ := countedController(t, "count_limit_other_tenant", 3, countlimit.Limit{Tenant: 2, Dimension: countlimit.Cards, Max: 0})
	reconcileTimes(t, c, dep, 4)
	if got := replicaNodes(t, st, dep.ID); got[node.ID] != 3 {
		t.Fatalf("replicas = %v, want 3 (the limit is tenant 2's)", got)
	}
	if counter.Ready() {
		t.Fatal("the usage was read for a tenant without a limit")
	}
	if got := lastSchedule(t, st, dep); got != "" {
		t.Fatalf("a refusal was recorded: %s", got)
	}
}
