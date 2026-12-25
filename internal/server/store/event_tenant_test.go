package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// tenantOwnedTopics are the topics whose key names a tenant-owned row.
var tenantOwnedTopics = []string{"deployment", "instance", "batch", "benchmark", "apikey"}

// ownedEvents reads what a step published on the tenant-owned topics.
type ownedEvents struct {
	t   *testing.T
	sub *bus.Subscription
}

func watchOwnedEvents(t *testing.T, st *Store) ownedEvents {
	t.Helper()
	sub := st.Bus.Subscribe(1024, tenantOwnedTopics...)
	t.Cleanup(sub.Close)
	return ownedEvents{t, sub}
}

func (o ownedEvents) drain() []bus.Event {
	var out []bus.Event
	for {
		select {
		case ev := <-o.sub.C():
			out = append(out, ev)
		default:
			return out
		}
	}
}

// expect checks that a step published every "topic/reason" of want, and
// that each event it published names tenant.
func (o ownedEvents) expect(step string, tenant TenantID, want ...string) {
	o.t.Helper()
	var got []string
	for _, ev := range o.drain() {
		got = append(got, ev.Topic+"/"+ev.Reason)
		if ev.Key == "" || ev.Tenant != uint(tenant) {
			o.t.Errorf("%s: %+v names tenant %d, want %d", step, ev, ev.Tenant, tenant)
		}
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			o.t.Errorf("%s: published %v, want %s among them", step, got, w)
		}
	}
}

func must(t *testing.T, step string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
}

// Every change of a tenant-owned row is announced with the row's tenant,
// also where the writer knows only the row's id: the event stream sends the
// key to nobody without it. Run with the guard the server's tests take:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestEventsNameTheTenant' ./internal/server/store/
func TestEventsNameTheTenantOfADeploymentsRows(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	secondTenant(t, st)
	node, err := st.RegisterNode("ev-node", HashToken("ev-token"), "ev-host")
	must(t, "node", err)
	seen := watchOwnedEvents(t, st)
	theirs := func(name string, replicas int) *Deployment {
		t.Helper()
		dep, err := st.CreateDeployment(&Deployment{TenantID: 2, Name: name, ServedName: name, Engine: "vllm", Sleepable: true, State: DeployActive, Replicas: replicas})
		must(t, "create deployment", err)
		return dep
	}
	replica := func(dep *Deployment, uuid, state string, nodeID uint) {
		t.Helper()
		raw, _ := json.Marshal(proto.InstanceDesiredState{UUID: uuid, DesiredState: "running", Sleepable: true})
		_, err := st.CreateInstance(&Instance{UUID: uuid, DeploymentID: dep.ID, NodeID: nodeID, State: state, DesiredStateJSON: string(raw)})
		must(t, "create instance", err)
	}
	dep := theirs("theirs", 2)
	seen.expect("create deployment", 2, "deployment/created")
	replica(dep, "a", proto.InstRunning, node.ID)
	replica(dep, "b", proto.InstRunning, node.ID)
	seen.expect("create instance", 2, "instance/created")

	id := dep.ID
	ctx := t.Context()
	both := []string{"a", "b"}
	placement := func() string {
		t.Helper()
		read, err := st.GetDeployment(id)
		must(t, "read", err)
		return read.Placement
	}
	order := LifecycleSchedule{DeploymentID: id, Action: ScheduleActionSleep, Weekdays: 1, SleepLevel: 1, Enabled: true}
	restartAt := time.Now().UTC().Truncate(time.Second)
	for _, step := range []struct {
		name string
		run  func() error
		want []string
	}{
		{"routing", func() error { return st.SetDeploymentRoutingPolicy(id, "round_robin") }, []string{"deployment/routing"}},
		{"health check", func() error { return st.SetDeploymentHealthCheck(id, true, 30) }, []string{"deployment/health_check"}},
		{"tokenize", func() error { return st.SetDeploymentTokenize(id, false) }, []string{"deployment/tokenize"}},
		{"placement", func() error { return st.SetDeploymentPlacement(id, placement(), `{"p":1}`, "[]", 0) }, []string{"deployment/placement"}},
		{"scheduled placement", func() error { return st.ScheduleDeploymentPlacement(ctx, id, placement(), `{"p":2}`, "[]", 0) }, []string{"deployment/placement"}},
		{"units auto", func() error { return st.SetDeploymentUnitsAuto(id, true, "", "") }, []string{"deployment/placement"}},
		{"desired state", func() error {
			in, err := st.InstanceByUUID("a")
			if err != nil {
				return err
			}
			return st.UpdateInstanceDesiredState("a", in.DesiredStateJSON)
		}, []string{"instance/desired-state"}},
		{"launch config", func() error { return st.UpdateDeploymentLaunchConfig(id, "{}", "", "{}") }, []string{"deployment/launch_config"}},
		{"launch config on the leader", func() error {
			return st.UpdateDeploymentLaunchConfigsOnLeader(ctx, []DeploymentLaunchConfigUpdate{{ID: id, QuickParamsJSON: "{}", ExtraArgs: "--x", SnapshotJSON: "{}", ExpectedQuickParamsJSON: "{}", ExpectedSnapshotJSON: "{}"}}, "")
		}, []string{"deployment/launch_config"}},
		{"catalog selection", func() error { return st.InTenant(2).SetDeploymentCatalogSelection(id, "{}", `{"s":1}`) }, []string{"deployment/catalog_selection"}},
		{"dGPU quota", func() error { return st.SetDeploymentDGPUQuota(id, 1<<30, both) }, []string{"deployment/" + DeploymentChangeDGPUQuota, "instance/desired-state"}},
		{"yield policy", func() error { return st.SetDeploymentYieldPolicy(id, yieldpolicy.Policy{}) }, []string{"deployment/yield-policy"}},
		{"node replacement", func() error { return st.SetDeploymentNodeReplaceAfter(id, 60) }, []string{"deployment/node-replace"}},
		{"requirements", func() error {
			return st.SetDeploymentRequirements(id, nodelabel.Requirements{"zone": {"a"}}, "")
		}, []string{"deployment/" + DeploymentChangeRequirements}},
		{"replicas", func() error { return st.ScaleDeploymentReplicas(id, 2, 3, nil) }, []string{"deployment/replicas"}},
		{"scheduled replicas", func() error { return st.ScheduleDeploymentReplicas(ctx, id, 3, 2) }, []string{"deployment/replicas"}},
		{"replica units", func() error {
			return st.SetDeploymentReplicaUnits(id, ReplicaUnitsPatch{From: placement(), Replicas: 2})
		}, []string{"deployment/replicas"}},
		{"scheduled replica units", func() error {
			return st.ScheduleDeploymentReplicaUnits(ctx, id, ReplicaUnitsPatch{From: placement(), Replicas: 2})
		}, []string{"deployment/replicas"}},
		{"schedule created", func() error { return st.CreateLifecycleSchedule(&order) }, []string{"deployment/schedule"}},
		{"schedule changed", func() error { return st.UpdateLifecycleSchedule(2, &order) }, []string{"deployment/schedule"}},
		{"schedule deleted", func() error { return st.DeleteLifecycleSchedule(2, id, order.ID) }, []string{"deployment/schedule"}},
		{"deployment sleep", func() error { return st.OrderDeploymentSleep(id, 1, proto.SleepModeWait) }, []string{"deployment/sleep"}},
		{"release holds", func() error { _, err := st.ReleaseSleepHolds(id); return err }, []string{"instance/sleep-held", "deployment/sleep"}},
		{"wake waiting", func() error { return st.MarkWakeWaiting(id, both, time.Now()) }, []string{"deployment/wake-waiting"}},
		{"wake waiting ends", func() error { return st.EndWakeWaiting(id, both) }, []string{"deployment/wake-waiting"}},
		{"instances' wake", func() error { return st.OrderInstancesSleep(id, both, 0, "") }, []string{"instance/desired-state", "deployment/sleep"}},
		{"sleep order", func() error {
			return st.WriteSleepOrder(dep, both, 1, proto.SleepModeWait, true, EventRecord{Code: "SLEEP_ORDERED"})
		}, []string{"instance/desired-state", "deployment/sleep"}},
		{"wake order", func() error { return st.OrderWake(dep, both, false, WakeRecord{Code: "WAKE_ORDERED"}) }, []string{"instance/desired-state", "deployment/sleep"}},
		{"whole sleep order", func() error { return st.WriteSleepOrder(dep, nil, 1, proto.SleepModeWait, true, EventRecord{}) }, []string{"deployment/sleep"}},
		{"whole wake order", func() error { return st.OrderWake(dep, both, true, WakeRecord{}) }, []string{"deployment/sleep"}},
		{"yield", func() error {
			_, err := st.OrderYieldSleeps([]YieldSleep{{TenantID: 2, DeploymentID: id, Instances: []string{"a"}, Level: 1, Mode: proto.SleepModeWait, Event: EventRecord{Code: "YIELDED_FOR_WAKE"}}})
			return err
		}, []string{"instance/desired-state", "deployment/sleep"}},
		{"status, same state", func() error {
			return st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "b", State: proto.InstRunning, Message: "ready"})
		}, []string{"instance/" + bus.ReasonProgress}},
		{"status, failed", func() error {
			return st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "b", State: proto.InstFailed, Message: "gone"})
		}, []string{"instance/" + proto.InstFailed}},
		{"rolling restart", func() error { return st.RequestRollingRestart(id, restartAt) }, []string{"deployment/restart", "instance/" + proto.InstRemoving}},
		{"rolling restart done", func() error { return st.FinishRollingRestart(id, restartAt) }, []string{"deployment/restart-done"}},
		{"edit", func() error {
			read, err := st.GetDeployment(id)
			if err != nil {
				return err
			}
			reqs, err := requirementsTx(st.db, id)
			if err != nil {
				return err
			}
			next := *read
			next.ExtraArgs = "--y"
			_, err = st.EditDeployment(read, reqs, DeploymentEdit{Next: &next, Requirements: nodelabel.Requirements{}, Apply: EditApplyNone})
			return err
		}, []string{"deployment/edit", "deployment/" + DeploymentChangeRequirements}},
		{"restart now", func() error { _, err := st.RestartDeploymentNow(id); return err }, []string{"deployment/restart", "instance/" + proto.InstRemoving}},
		{"failed by the server", func() error {
			return st.SetInstanceFailed("a", proto.RuntimeFailure{Code: proto.ErrorEngineHealthTimeout}, "timeout")
		}, []string{"instance/" + proto.InstFailed}},
		{"peers", func() error {
			wrote, err := st.AddFailurePeers("a", []proto.PeerOutput{{Rank: 1}})
			if err == nil && !wrote {
				return errors.New("wrote nothing")
			}
			return err
		}, []string{"instance/" + proto.InstFailed}},
		{"scheduling transaction", func() error {
			return st.WithSchedulingTx(ctx, func(tx *SchedulingTx) error {
				return tx.CreateInstance(&Instance{UUID: "c", DeploymentID: id})
			})
		}, []string{"instance/created"}},
		{"placement decision", func() error {
			return st.CreateInstances(ctx, []*Instance{{UUID: "d", DeploymentID: id}}, nil)
		}, []string{"instance/created"}},
		{"instance deleted", func() error { return st.DeleteInstance("d") }, []string{"instance/deleted"}},
		{"stopped", func() error { return st.SetDeploymentState(id, DeployStopped) }, []string{"deployment/state:" + string(DeployStopped)}},
		{"started", func() error { _, err := st.StartDeployment(id); return err }, []string{"deployment/state:" + string(DeployActive)}},
		{"priority step", func() error {
			if err := st.db.Model(&Deployment{}).Where("id = ?", id).Update("priority_scheduling", true).Error; err != nil {
				return err
			}
			// A new store has the step recorded as done.
			if err := st.db.Where("name = ?", DataStepPriorityScheduling).Delete(&DataStep{}).Error; err != nil {
				return err
			}
			_, err := st.CompletePrioritySchedulingStep(map[uint]PriorityOffReason{id: {Code: "R"}})
			return err
		}, []string{"deployment/" + DeploymentChangePriorityScheduling}},
		{"deployment deleted", func() error { return st.DeleteDeployment(id) }, []string{"deployment/deleted", "instance/deleted"}},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		seen.expect(step.name, 2, step.want...)
	}

	// The rows that go with a node.
	leaving := theirs("leaving", 1)
	replica(leaving, "leaving-1", proto.InstRemoving, node.ID)
	seen.drain()
	must(t, "delete node", st.DeleteNode(node.UUID))
	seen.expect("delete node", 2, "instance/deleted")

	// The default tenant's rows name it too.
	mine, err := st.CreateDeployment(&Deployment{Name: "mine", ServedName: "mine"})
	must(t, "create", err)
	must(t, "routing", st.SetDeploymentRoutingPolicy(mine.ID, "round_robin"))
	seen.expect("default tenant", DefaultTenantID, "deployment/created", "deployment/routing")
}

func TestEventsNameTheTenantOfItsBatchesRunsAndKeys(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	second := secondTenant(t, st)
	seen := watchOwnedEvents(t, st)
	now := time.Now().UTC()

	user := User{TenantID: 2, Username: "carol", Role: "user"}
	must(t, "user", st.db.Create(&user).Error)
	full, err := second.CreateScopedAPIKey("theirs", user.ID, APIKeyScope{})
	must(t, "create key", err)
	keys, err := second.ListAPIKeys()
	must(t, "list keys", err)
	if len(keys) != 1 || !strings.HasPrefix(full, keys[0].Prefix) {
		t.Fatalf("keys = %+v", keys)
	}
	seen.expect("create key", 2, "apikey/created")
	must(t, "scope key", second.SetAPIKeyScope(keys[0].Prefix, APIKeyScope{}))
	seen.expect("scope key", 2, "apikey/updated")
	must(t, "key priority", second.SetAPIKeyPriority(keys[0].Prefix, APIKeyPriority{}))
	seen.expect("key priority", 2, "apikey/updated")
	must(t, "revoke key", second.RevokeAPIKey(keys[0].Prefix))
	seen.expect("revoke key", 2, "apikey/revoked")
	_, err = second.CreateScopedAPIKey("another", user.ID, APIKeyScope{})
	must(t, "create key", err)
	_, revoked, err := second.RevokeUserAPIKeys(user.ID)
	if err != nil || revoked != 1 {
		t.Fatalf("revoke the account's keys = %d, %v", revoked, err)
	}
	seen.expect("revoke the account's keys", 2, "apikey/revoked")

	for _, id := range []string{"batch_1", "batch_2"} {
		must(t, "create batch", second.CreateBatch(newBatchRow(id, user.ID, now), nil))
	}
	seen.expect("create batch", 2, "batch/"+BatchValidating)
	started, err := st.StartBatch("batch_1", now)
	if err != nil || !started {
		t.Fatalf("start batch = %v, %v", started, err)
	}
	seen.expect("start batch", 2, "batch/"+BatchInProgress)
	if again, err := st.StartBatch("batch_1", now); err != nil || again {
		t.Fatalf("start a started batch = %v, %v", again, err)
	}
	must(t, "hold batch", st.HoldBatch("batch_1", "X", "x"))
	seen.expect("hold batch", 2, "batch/held")
	must(t, "finalize batch", st.BeginBatchFinalize("batch_1", now))
	seen.expect("finalize batch", 2, "batch/"+BatchFinalizing)
	must(t, "finish batch", st.FinishBatch("batch_1", BatchFinish{Status: BatchCompleted, At: now}))
	seen.expect("finish batch", 2, "batch/"+BatchCompleted)
	_, err = second.RequestBatchCancel("batch_2", now)
	must(t, "cancel batch", err)
	seen.expect("cancel batch", 2, "batch/"+BatchCancelling)

	run := func(origin, state string) *BenchmarkRun {
		t.Helper()
		created, err := second.CreateBenchmarkRun(&BenchmarkRun{Name: origin, LoadOrigin: origin}, BenchmarkConflictStart)
		must(t, "create run", err)
		must(t, "set run state", st.db.Model(&BenchmarkRun{}).Where("id = ?", created.ID).Update("state", state).Error)
		return created
	}
	writes := st.BenchmarkExecutionWrites(t.Context())
	first := run("server", "pending")
	seen.expect("create run", 2, "benchmark/created")
	claimed, err := writes.Claim(first.ID)
	if err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	seen.expect("claim", 2, "benchmark/status")
	point, _ := json.Marshal(proto.BenchmarkPointResult{Seq: 1, State: "running"})
	must(t, "status", writes.ApplyStatus(proto.BenchmarkStatus{ID: first.ID, State: "running", Point: point}))
	seen.expect("status", 2, "benchmark/status")
	must(t, "detail", st.SetBenchmarkPointDetail(first.TenantID, first.ID, 1, "x.gz"))
	seen.expect("detail", 2, "benchmark/detail")
	must(t, "warning", st.AddBenchmarkWarning(first.ID, "W"))
	seen.expect("warning", 2, "benchmark/warning")
	must(t, "cancel run", second.CancelBenchmarkRun(first.ID, "stop"))
	seen.expect("cancel run", 2, "benchmark/canceled")
	late, _ := json.Marshal(proto.BenchmarkPointResult{Seq: 2, State: "canceled"})
	must(t, "late point", writes.ApplyStatus(proto.BenchmarkStatus{ID: first.ID, State: "canceled", Point: late}))
	seen.expect("late point", 2, "benchmark/point")
	must(t, "delete run", second.DeleteBenchmarkRun(first.ID))
	seen.expect("delete run", 2, "benchmark/deleted")

	run("server", "running")
	failed, err := writes.FailInterrupted(nil, false)
	if err != nil || len(failed) != 1 {
		t.Fatalf("interrupted = %v, %v", failed, err)
	}
	seen.expect("interrupted", 2, "benchmark/created", "benchmark/status")

	free, gone, old := run("node-a", "queued"), run("node-b", "queued"), run("node-c", "queued")
	must(t, "age", st.db.Model(&BenchmarkRun{}).Where("id = ?", old.ID).Update("created_at", now.Add(-2*time.Hour)).Error)
	seen.drain()
	out, err := st.AdmitBenchmarkRuns(BenchmarkAdmissionRound{Now: now, MaxWait: time.Hour,
		Admit: []BenchmarkAdmission{{RunID: free.ID}}, Gone: []BenchmarkTargetGone{{RunID: gone.ID, What: "deployment", ID: "7"}}})
	if err != nil || len(out.Admitted) != 1 || len(out.Failed) != 1 || len(out.Expired) != 1 {
		t.Fatalf("admission = %+v, %v", out, err)
	}
	events := seen.drain()
	if len(events) != 3 {
		t.Fatalf("admission published %+v, want three events", events)
	}
	for _, ev := range events {
		if ev.Tenant != 2 {
			t.Errorf("admission: %+v, want tenant 2", ev)
		}
	}
}

// A notice the scanner replays has no tenant to name: the row that owes it
// does not record one, and the stream then sends it without its key.
func TestReplayedNoticeNamesNoTenant(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	seen := watchOwnedEvents(t, st)
	must(t, "owe a notice", saveUnpublishedNotification(st.db, CommittedNotification{RequestKey: instanceNotifyKey("lost"), ResourceID: "lost", Topic: "instance", Reason: "created"}))
	if n, err := st.ReconcileDroppedNotifications(t.Context()); err != nil || n != 1 {
		t.Fatalf("replayed %d, %v", n, err)
	}
	if got := seen.drain(); len(got) != 1 || got[0] != (bus.Event{Topic: "instance", Key: "lost", Reason: "created"}) {
		t.Fatalf("replay = %+v", got)
	}
	if created, err := st.EnsureDefaultAPIKey(); err != nil || !created {
		t.Fatalf("default key = %v, %v", created, err)
	}
	seen.expect("default key", DefaultTenantID, "apikey/created")
}

// updateReturningTenant counts and fails as Updates does: callers tell a
// missing row and a lost race from its RowsAffected.
func TestUpdateReturningTenantCountsRowsAsUpdatesDoes(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	secondTenant(t, st)
	dep, err := st.CreateDeployment(&Deployment{TenantID: 2, Name: "d", ServedName: "d"})
	must(t, "create", err)
	for _, uuid := range []string{"x", "y"} {
		_, err := st.CreateInstance(&Instance{UUID: uuid, DeploymentID: dep.ID})
		must(t, "instance", err)
	}
	rows := acrossTenants(st.db).db.Model(&Instance{}).Where("deployment_id = ?", dep.ID)
	if tenant, res := updateReturningTenant[Instance](rows, map[string]any{"message": "m"}); tenant != 2 || res.RowsAffected != 2 || res.Error != nil {
		t.Fatalf("two rows: tenant %d, rows %d, %v", tenant, res.RowsAffected, res.Error)
	}
	none := acrossTenants(st.db).db.Model(&Instance{}).Where("uuid = ?", "z")
	if tenant, res := updateReturningTenant[Instance](none, map[string]any{"message": "m"}); tenant != 0 || res.RowsAffected != 0 || res.Error != nil {
		t.Fatalf("no row: tenant %d, rows %d, %v", tenant, res.RowsAffected, res.Error)
	}
	bad := acrossTenants(st.db).db.Model(&Instance{}).Where("no_such_column = 1")
	if _, res := updateReturningTenant[Instance](bad, map[string]any{"message": "m"}); res.Error == nil {
		t.Fatal("a failed statement answered no error")
	}
	before, err := st.GetDeployment(dep.ID)
	must(t, "read", err)
	time.Sleep(2 * time.Millisecond)
	must(t, "yield policy", st.SetDeploymentYieldPolicy(dep.ID, yieldpolicy.Policy{}))
	after, err := st.GetDeployment(dep.ID)
	must(t, "read", err)
	if !after.UpdatedAt.After(before.UpdatedAt) {
		t.Fatalf("updated_at %v did not move from %v", after.UpdatedAt, before.UpdatedAt)
	}
	if err := st.SetDeploymentNodeReplaceAfter(9999, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing deployment = %v", err)
	}
	if err := st.SetDeploymentPlacement(dep.ID, "not what is stored", "", "", 0); !errors.Is(err, ErrStateChanged) {
		t.Fatalf("lost race = %v", err)
	}
}

// A change of a tenant-owned topic goes through publishOwned, which asks for
// the tenant. PublishChange names none, and the stream would then send the
// key to nobody, so only the batched progress of a node's instances, which
// is written by UUID on the per-report path and whose key no reader uses,
// may still take it.
func TestTenantOwnedTopicsArePublishedWithATenant(t *testing.T) {
	entries, err := os.ReadDir(".")
	must(t, "list", err)
	var found []string
	fset := token.NewFileSet()
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		must(t, "parse", err)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "PublishChange" {
				return true
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok {
				if topic, _ := strconv.Unquote(lit.Value); slices.Contains(tenantOwnedTopics, topic) {
					found = append(found, fmt.Sprintf("%s: %s", entry.Name(), topic))
				}
			}
			return true
		})
	}
	if want := []string{"instance_progress.go: instance"}; !slices.Equal(found, want) {
		t.Fatalf("PublishChange on tenant-owned topics in %v, want only %v", found, want)
	}
}
