package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/diagnostics"
)

func TestDiagnosticsRepoNilSafety(t *testing.T) {
	var nilStore *Store
	if got := nilStore.DiagnosticsRepo(); got != nil {
		t.Fatalf("nil Store.DiagnosticsRepo() = %v, want nil", got)
	}
	var nilRepo *DiagnosticsRepo
	ctx := context.Background()
	if err := nilRepo.OpenDebugSession(ctx, diagnostics.SessionRecord{}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("OpenDebugSession on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if err := nilRepo.EndDebugSession(ctx, "s1", diagnostics.EndedStopped, time.Now()); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("EndDebugSession on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.EndOpenDebugSessions(ctx, "", diagnostics.EndedStopped, time.Now()); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("EndOpenDebugSessions on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, _, err := nilRepo.LastDebugSession(ctx); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("LastDebugSession on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.DeploymentNodes([]uint{1}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("DeploymentNodes on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if id, unknown := nilRepo.UnknownDeployment([]uint{7}); !unknown || id != 7 {
		t.Fatalf("UnknownDeployment on nil repo = (%d, %v), want (7, true)", id, unknown)
	}
	if uuid, unknown := nilRepo.UnknownNode([]string{"n1"}); !unknown || uuid != "n1" {
		t.Fatalf("UnknownNode on nil repo = (%q, %v), want (n1, true)", uuid, unknown)
	}
	if _, err := nilRepo.InstanceNodes([]string{"i1"}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("InstanceNodes on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.DeploymentInstances([]uint{1}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("DeploymentInstances on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.DeploymentStartup(1); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("DeploymentStartup on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.EventInstances(1, time.Time{}, time.Time{}, 1); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("EventInstances on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.SuggestScope(ctx, time.Now().Add(-time.Hour), 10, 10); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("SuggestScope on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, _, err := nilRepo.SnapshotRecords(ctx, diagnostics.SnapshotScope{}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("SnapshotRecords on nil repo = %v, want errNilDiagnosticsStore", err)
	}
}

// startupDeployment is a deployment with a failed instance on a node, and
// events that also name an instance since removed.
func startupDeployment(t *testing.T) (st *Store, dep *Deployment, node *Node, base time.Time) {
	t.Helper()
	st = newTestStore(t)
	tenant := st.InTenant(DefaultTenantID)
	dep, err := tenant.CreateDeploymentWithRequirements(&Deployment{Name: "chat", ServedName: "chat", OwnerAccountID: timelineOwner(t, tenant)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	node = &Node{UUID: "node-a", Hostname: "gpu-a"}
	if err := st.DB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	base = time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	inst := &Instance{TenantID: DefaultTenantID, UUID: "leader", DeploymentID: dep.ID, NodeID: node.ID, State: "failed", CreatedAt: base}
	if err := st.DB().Create(inst).Error; err != nil {
		t.Fatal(err)
	}
	row := func(uuid, node string, at time.Time) InstanceEvent {
		return InstanceEvent{DeploymentID: dep.ID, InstanceUUID: uuid, NodeUUID: node, Kind: EventKindLifecycle, Data: "{}", CreatedAt: at}
	}
	rows := []InstanceEvent{
		row("before", "node-z", base.Add(-time.Hour)),
		row("follower", "node-b", base.Add(time.Second)),
		row("follower", "node-b", base.Add(2*time.Second)),
		row("", "", base.Add(3*time.Second)),
		row("leader", "node-a", base.Add(4*time.Second)),
	}
	if err := st.DB().Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return st, dep, node, base
}

func TestDiagnosticsStartupRecordsReachRemovedInstances(t *testing.T) {
	st, dep, _, base := startupDeployment(t)
	repo := st.DiagnosticsRepo()
	got, err := repo.DeploymentStartup(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(dep.CreatedAt) || len(got.Instances) != 1 || got.Instances[0].UUID != "leader" || got.Instances[0].State != "failed" ||
		got.Instances[0].NodeUUID != "node-a" || !got.Instances[0].CreatedAt.Equal(base) {
		t.Fatalf("startup = %+v", got)
	}
	named, err := repo.EventInstances(dep.ID, base, base.Add(time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []diagnostics.StartupInstance{{UUID: "leader", NodeUUID: "node-a"}, {UUID: "follower", NodeUUID: "node-b"}}
	if !slices.Equal(named, want) {
		t.Fatalf("named = %+v, want %+v", named, want)
	}
	if named, err = repo.EventInstances(dep.ID, base, base.Add(time.Minute), 1); err != nil || !slices.Equal(named, want[:1]) {
		t.Fatalf("limited = %+v (%v)", named, err)
	}
}

// The records hold the window's latest events, however long the deployment's
// history is, and what a model file of the chosen nodes and of a shared
// storage says of its download.
func TestDiagnosticsSnapshotKeepsTheLatestEventsAndTheModelFiles(t *testing.T) {
	st, dep, node, base := startupDeployment(t)
	rows := make([]InstanceEvent, snapshotEventsPerScope)
	for i := range rows {
		rows[i] = InstanceEvent{DeploymentID: dep.ID, InstanceUUID: "leader", Kind: EventKindLifecycle, Data: "{}", CreatedAt: base.Add(10*time.Second + time.Duration(i)*time.Millisecond)}
	}
	rows[len(rows)-1].Code = "LAST"
	if err := st.DB().CreateInBatches(&rows, 500).Error; err != nil {
		t.Fatal(err)
	}
	files := []ModelFile{
		{ModelID: 1, StorageID: 1, NodeID: node.ID, State: "failed", Message: "403 from the hub"},
		{ModelID: 1, StorageID: 2, State: "present"},
		{ModelID: 1, StorageID: 1, NodeID: node.ID + 1, State: "present"},
	}
	if err := st.DB().Create(&files).Error; err != nil {
		t.Fatal(err)
	}
	docs, _, err := st.DiagnosticsRepo().SnapshotRecords(context.Background(), diagnostics.SnapshotScope{
		From: base, To: base.Add(time.Minute), DeploymentIDs: []uint{dep.ID}, InstanceUUIDs: []string{"leader", "follower"}, NodeUUIDs: []string{"node-a"}})
	if err != nil {
		t.Fatal(err)
	}
	events, _ := docs["events"].([]InstanceEvent)
	if len(events) != snapshotEventsPerScope || events[len(events)-1].Code != "LAST" || events[0].ID >= events[1].ID {
		t.Fatalf("%d events, the last %+v", len(events), events[len(events)-1])
	}
	got, _ := docs["model_files"].(map[string][]ModelFile)
	if len(got) != 2 || len(got["node-a"]) != 1 || got["node-a"][0].Message != "403 from the hub" || len(got["shared"]) != 1 || got["shared"][0].StorageID != 2 {
		t.Fatalf("model files = %+v", got)
	}
}

func TestDiagnosticsSuggestScopePrioritizesFailuresAndFallsBackToActive(t *testing.T) {
	st := newTestStore(t)
	tenant := st.InTenant(DefaultTenantID)
	owner := timelineOwner(t, tenant)
	depFail, err := tenant.CreateDeploymentWithRequirements(&Deployment{Name: "dep-fail", ServedName: "dep-fail", OwnerAccountID: owner}, nil)
	if err != nil {
		t.Fatal(err)
	}
	depHealthy, err := tenant.CreateDeploymentWithRequirements(&Deployment{Name: "dep-ok", ServedName: "dep-ok", OwnerAccountID: owner}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nodeA := &Node{UUID: "node-a", Hostname: "gpu-a"}
	nodeB := &Node{UUID: "node-b", Hostname: "gpu-b"}
	if err := st.DB().Create(nodeA).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(nodeB).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// Healthy deployment has a running instance on node-b.
	if err := st.DB().Create(&Instance{TenantID: DefaultTenantID, UUID: "inst-ok", DeploymentID: depHealthy.ID, NodeID: nodeB.ID, State: "running", CreatedAt: now.Add(-time.Hour), UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	// When no failures exist, SuggestScope falls back to active deployments and their nodes.
	repo := st.DiagnosticsRepo()
	healthyScope, err := repo.SuggestScope(context.Background(), now.Add(-24*time.Hour), 10, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(healthyScope.DeploymentIDs, []uint{depHealthy.ID}) || len(healthyScope.FailedDeploymentIDs) != 0 || !slices.Equal(healthyScope.NodeUUIDs, []string{"node-b"}) {
		t.Fatalf("healthy fallback scope = %+v", healthyScope)
	}

	// Add a recent failure event for depFail on node-a (even with no live instance row).
	if err := st.DB().Create(&InstanceEvent{
		DeploymentID: depFail.ID,
		InstanceUUID: "inst-gone",
		NodeUUID:     "node-a",
		Kind:         "state",
		Code:         "INSTANCE_STATUS_UPDATED",
		Data:         `{"state":"failed","failure":{"code":"CONTAINER_EXITED"}}`,
		CreatedAt:    now.Add(-10 * time.Minute),
	}).Error; err != nil {
		t.Fatal(err)
	}
	failScope, err := repo.SuggestScope(context.Background(), now.Add(-24*time.Hour), 10, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(failScope.DeploymentIDs, []uint{depFail.ID}) || !slices.Equal(failScope.FailedDeploymentIDs, []uint{depFail.ID}) {
		t.Fatalf("failed scope deployments = %+v", failScope)
	}
	// Failed deployment's node comes first, followed by other recently active nodes.
	if !slices.Equal(failScope.NodeUUIDs, []string{"node-a", "node-b"}) {
		t.Fatalf("failed scope nodes = %v, want [node-a node-b]", failScope.NodeUUIDs)
	}
}

// What is suggested can be collected: the deployments' instances together fit
// in one collection, and a deployment that does not fit gives way to the next.
func TestDiagnosticsSuggestScopeFitsInOneCollection(t *testing.T) {
	st := newTestStore(t)
	tenant := st.InTenant(DefaultTenantID)
	owner := timelineOwner(t, tenant)
	now := time.Now().UTC()
	add := func(name string, replicas int) uint {
		dep, err := tenant.CreateDeploymentWithRequirements(&Deployment{Name: name, ServedName: name, OwnerAccountID: owner}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range replicas {
			if err := st.DB().Create(&Instance{TenantID: DefaultTenantID, UUID: fmt.Sprintf("%s-%d", name, i), DeploymentID: dep.ID, State: "failed", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
				t.Fatal(err)
			}
		}
		return dep.ID
	}
	small := add("small", 1)
	large := add("large", 5)
	pair := add("pair", 2)
	got, err := st.DiagnosticsRepo().SuggestScope(context.Background(), now.Add(-24*time.Hour), 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.DeploymentIDs, []uint{pair, small}) || !slices.Equal(got.FailedDeploymentIDs, []uint{pair, large, small}) {
		t.Fatalf("scope = %+v, want deployments %v", got, []uint{pair, small})
	}

	// None of the failed ones fits: healthy deployments are not offered instead.
	healthy := add("healthy", 1)
	if err := st.DB().Model(&Instance{}).Where("deployment_id = ?", healthy).Update("state", "running").Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint{small, pair} {
		if err := st.DB().Where("deployment_id = ?", id).Delete(&Instance{}).Error; err != nil {
			t.Fatal(err)
		}
	}
	got, err = st.DiagnosticsRepo().SuggestScope(context.Background(), now.Add(-24*time.Hour), 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.DeploymentIDs) != 0 || !slices.Equal(got.FailedDeploymentIDs, []uint{large}) {
		t.Fatalf("scope = %+v, want no deployment and %d named as failed", got, large)
	}
}
