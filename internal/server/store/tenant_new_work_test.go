package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// newWorkRig is tenant 2 with an account, an active and a stopped
// deployment and a batch input file, all made before the tenant is
// disabled.
type newWorkRig struct {
	st              *Store
	tenant          *TenantStore
	owner           *User
	active, stopped *Deployment
}

func newNewWorkRig(t *testing.T) *newWorkRig {
	t.Helper()
	st := openUserIdentitiesStore(t)
	tenant := secondTenant(t, st)
	owner, err := tenant.CreateLocalUser("tess", "", tenantTwoPassword)
	if err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode("tenant-work-node", HashToken("token"), "tenant-work-node")
	if err != nil {
		t.Fatal(err)
	}
	active, err := tenant.CreateDeploymentWithRequirements(&Deployment{OwnerAccountID: owner.ID, ModelID: 1, NodeID: node.ID, Name: "awake", ServedName: "awake", Engine: "vllm", Sleepable: true, Replicas: 2, Placement: `{"tp":1,"units":[{},{}]}`, State: DeployActive}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := tenant.CreateDeploymentWithRequirements(&Deployment{OwnerAccountID: owner.ID, ModelID: 1, NodeID: node.ID, Name: "idle", ServedName: "idle", Engine: "vllm", Replicas: 1, State: DeployStopped}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, uuid := range []string{"awake-a", "awake-b"} {
		raw, _ := json.Marshal(proto.InstanceDesiredState{UUID: uuid, DesiredState: "running", Sleepable: true})
		if _, err := st.CreateInstance(&Instance{TenantID: 2, UUID: uuid, DeploymentID: active.ID, NodeID: node.ID, State: proto.InstRunning, DesiredStateJSON: string(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tenant.CreateBatchFile(&BatchFile{ID: "file-in", UserID: owner.ID, Purpose: BatchFilePurposeInput, Filename: "in.jsonl", Lines: 1, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return &newWorkRig{st: st, tenant: tenant, owner: owner, active: active, stopped: stopped}
}

func (r *newWorkRig) batch(id string) *Batch {
	now := time.Now().UTC()
	return &Batch{ID: id, UserID: r.owner.ID, Endpoint: "/v1/chat/completions", InputFileID: "file-in", CompletionWindow: "24h", Status: BatchValidating, Total: 1, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)}
}

// Every store write that starts new work refuses a disabled tenant with
// ErrTenantDisabled and writes nothing, whoever calls it (the API, the
// automation, a compiled module through the deployment service): a new or
// cloned deployment, starting a stopped one, more replicas (by count or by a
// list of units), a wake, a batch and a benchmark run. The writes that
// reduce are served: fewer replicas, a list of as many units, sleeping. The
// tenant's batches and deployments from before stay as they were; once it is
// enabled, every write is served again.
func TestADisabledTenantStartsNoNewWork(t *testing.T) {
	r := newNewWorkRig(t)
	st, tenant := r.st, r.tenant
	if err := tenant.CreateBatch(r.batch("batch_before"), nil); err != nil {
		t.Fatal(err)
	}
	if err := st.OrderDeploymentSleep(r.active.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 2, LockReasonPolicy); err != nil {
		t.Fatal(err)
	}

	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrTenantDisabled) {
			t.Fatalf("%s = %v, want ErrTenantDisabled", what, err)
		}
	}
	_, err := tenant.CreateDeploymentWithRequirements(&Deployment{OwnerAccountID: r.owner.ID, ModelID: 1, Name: "new", ServedName: "new", Engine: "vllm", Replicas: 1}, nil)
	refused("create", err)
	clone := *r.active
	clone.ID, clone.Name, clone.ServedName = 0, "awake-clone", "awake-clone"
	_, err = tenant.CreateDeploymentWithRequirements(&clone, nil)
	refused("clone", err)
	_, err = st.StartDeployment(r.stopped.ID)
	refused("start", err)
	refused("more replicas", st.ScaleDeploymentReplicas(r.active.ID, 2, 3, nil))
	refused("more scheduled replicas", st.ScheduleDeploymentReplicas(context.Background(), r.active.ID, 2, 3))
	refused("more listed replicas", st.SetDeploymentReplicaUnits(r.active.ID, ReplicaUnitsPatch{From: r.active.Placement, Placement: `{"tp":1,"units":[{},{},{}]}`, NodeIDs: "[]", Replicas: 3}))
	refused("a wake", st.OrderWake(r.active, []string{"awake-a"}, false, WakeRecord{Code: EventWakeOrdered}))
	refused("a whole wake", st.OrderWake(r.active, []string{"awake-a", "awake-b"}, true, WakeRecord{Code: "AUTO_WAKE"}))
	refused("a batch", tenant.CreateBatch(r.batch("batch_after"), nil))
	_, err = tenant.CreateBenchmarkRun(&BenchmarkRun{LoadOrigin: "server", Mode: "grid"}, BenchmarkConflictStart)
	refused("a benchmark run", err)

	deps, err := tenant.ListDeployments()
	if err != nil || len(deps) != 2 {
		t.Fatalf("deployments = %d %v, want the two from before only", len(deps), err)
	}
	if dep, err := tenant.Deployment(r.stopped.ID); err != nil || dep.State != DeployStopped {
		t.Fatalf("the stopped deployment = %+v %v, want it still stopped", dep, err)
	}
	if b, err := tenant.GetBatch("batch_before"); err != nil || b.Status != BatchValidating {
		t.Fatalf("the batch from before = %+v %v, want it kept", b, err)
	}
	if _, err := tenant.GetBatch("batch_after"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the refused batch = %v, want none written", err)
	}
	runs, _, err := tenant.BenchmarkRunPage(BenchmarkRunFilter{}, 0, 200)
	if err != nil || len(runs) != 0 {
		t.Fatalf("benchmark runs = %v %v, want none", runs, err)
	}

	// Reducing writes are served.
	if err := st.ScaleDeploymentReplicas(r.active.ID, 2, 1, nil); err != nil {
		t.Fatalf("fewer replicas = %v", err)
	}
	if err := st.SetDeploymentReplicaUnits(r.active.ID, ReplicaUnitsPatch{From: r.active.Placement, Placement: `{"tp":1,"units":[{}]}`, NodeIDs: "[]", Replicas: 1}); err != nil {
		t.Fatalf("a list of as many units = %v", err)
	}
	if err := st.OrderDeploymentSleep(r.active.ID, 1, proto.SleepModeWait); err != nil {
		t.Fatalf("a sleep = %v", err)
	}

	if _, err := st.EnableTenant(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartDeployment(r.stopped.ID); err != nil {
		t.Fatalf("start after the enable = %v", err)
	}
	if err := st.ScaleDeploymentReplicas(r.active.ID, 1, 2, nil); err != nil {
		t.Fatalf("more replicas after the enable = %v", err)
	}
	if err := st.OrderWake(r.active, []string{"awake-a"}, false, WakeRecord{Code: EventWakeOrdered}); err != nil {
		t.Fatalf("a wake after the enable = %v", err)
	}
	if err := tenant.CreateBatch(r.batch("batch_after"), nil); err != nil {
		t.Fatalf("a batch after the enable = %v", err)
	}
	if _, err := tenant.CreateBenchmarkRun(&BenchmarkRun{LoadOrigin: "server", Mode: "grid"}, BenchmarkConflictStart); err != nil {
		t.Fatalf("a benchmark run after the enable = %v", err)
	}
	if _, err := tenant.CreateDeploymentWithRequirements(&Deployment{OwnerAccountID: r.owner.ID, ModelID: 1, Name: "new", ServedName: "new", Engine: "vllm", Replicas: 1}, nil); err != nil {
		t.Fatalf("create after the enable = %v", err)
	}
}

// The new-work writes read the tenant's row in their own transaction, so a
// disable another process wrote refuses them at once, without waiting for
// this process's next read of the states.
func TestNewWorkReadsTheTenantsRowNotTheSnapshot(t *testing.T) {
	r := newNewWorkRig(t)
	if err := r.st.LoadTenantStates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.st.DB().Exec(`UPDATE tenants SET disabled_at = ?, disable_reason = ? WHERE id = 2`, time.Now().UTC(), LockReasonAdmin).Error; err != nil {
		t.Fatal(err)
	}
	if r.st.TenantRefusal(2) != nil {
		t.Fatal("the snapshot already saw the disable; the test proves nothing")
	}
	if _, err := r.st.StartDeployment(r.stopped.ID); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("start = %v, want ErrTenantDisabled", err)
	}
	if err := r.tenant.CreateBatch(r.batch("batch_after"), nil); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("batch = %v, want ErrTenantDisabled", err)
	}
}

// The default tenant's new work never reads a tenant's state: with the
// tenants table unreadable, its deployments still start and its batches are
// still created.
func TestTheDefaultTenantsNewWorkNeverReadsATenantState(t *testing.T) {
	st := openUserIdentitiesStore(t)
	dep, err := st.CreateDeployment(&Deployment{ModelID: 1, Name: "home", ServedName: "home", Engine: "vllm", Replicas: 1, State: DeployStopped})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`ALTER TABLE tenants RENAME TO tenants_away`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartDeployment(dep.ID); err != nil {
		t.Fatalf("start in the default tenant = %v", err)
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatalf("more replicas in the default tenant = %v", err)
	}
}

// An edit of a disabled tenant's deployment that starts it, wakes it, adds
// replicas or restarts it is new work, refused with ErrTenantDisabled and
// written not at all; so are the restarts asked for on their own, which would
// take the running replicas away with nothing to replace them. An edit of the
// configuration alone is served.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestADisabledTenantsEdits' ./internal/server/store/
func TestADisabledTenantsEditsStartNoNewWork(t *testing.T) {
	r := newNewWorkRig(t)
	st, tenant := r.st, r.tenant
	if _, err := st.DisableTenant(context.Background(), 2, LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	edit := func(id uint, change func(*Deployment, *DeploymentEdit)) error {
		t.Helper()
		read, err := tenant.Deployment(id)
		if err != nil {
			t.Fatal(err)
		}
		next := *read
		e := DeploymentEdit{Next: &next, Apply: EditApplyNone}
		change(&next, &e)
		_, err = st.EditDeployment(read, readReqs(t, st, id), e)
		return err
	}
	for name, c := range map[string]struct {
		id     uint
		change func(*Deployment, *DeploymentEdit)
	}{
		"a start":           {r.stopped.ID, func(_ *Deployment, e *DeploymentEdit) { e.Start = true }},
		"a wake":            {r.active.ID, func(_ *Deployment, e *DeploymentEdit) { e.Wake = true }},
		"more replicas":     {r.active.ID, func(d *Deployment, _ *DeploymentEdit) { d.Replicas = 3 }},
		"a restart":         {r.active.ID, func(_ *Deployment, e *DeploymentEdit) { e.Apply = EditApplyAll }},
		"a rolling restart": {r.active.ID, func(_ *Deployment, e *DeploymentEdit) { e.Apply = EditApplyRolling }},
		"more PD units":     {r.active.ID, func(d *Deployment, _ *DeploymentEdit) { d.Placement = pdUnits(2, 1) }},
	} {
		if err := edit(c.id, func(d *Deployment, e *DeploymentEdit) { d.ExtraArgs = "--seed 7"; c.change(d, e) }); !errors.Is(err, ErrTenantDisabled) {
			t.Errorf("%s = %v, want ErrTenantDisabled", name, err)
		}
	}
	if err := st.RestartReplica(r.active.ID, []string{"awake-a"}, proto.InstDraining); !errors.Is(err, ErrTenantDisabled) {
		t.Errorf("a replica's restart = %v, want ErrTenantDisabled", err)
	}
	if _, err := st.RestartDeploymentNow(r.active.ID); !errors.Is(err, ErrTenantDisabled) {
		t.Errorf("a restart = %v, want ErrTenantDisabled", err)
	}
	if err := st.RequestRollingRestart(r.active.ID, time.Now().UTC()); !errors.Is(err, ErrTenantDisabled) {
		t.Errorf("a rolling restart = %v, want ErrTenantDisabled", err)
	}
	for _, id := range []uint{r.active.ID, r.stopped.ID} {
		dep, err := tenant.Deployment(id)
		if err != nil || dep.ExtraArgs != "" || dep.Replicas > 2 || id == r.stopped.ID && dep.State != DeployStopped {
			t.Fatalf("deployment %d = %+v %v, want it unchanged", id, dep, err)
		}
	}
	insts, err := st.InstancesForDeployment(r.active.ID)
	if err != nil || len(insts) != 2 || insts[0].State != proto.InstRunning || insts[1].State != proto.InstRunning {
		t.Fatalf("instances = %+v %v, want both still running", insts, err)
	}

	if err := edit(r.active.ID, func(d *Deployment, _ *DeploymentEdit) { d.ExtraArgs = "--seed 7"; d.Replicas = 1 }); err != nil {
		t.Fatalf("an edit of the configuration and fewer replicas = %v, want it served", err)
	}
	// A unit moved to another node is a new one (the running replica would
	// drain and its replacement wait), by an edit or by a list of units;
	// fewer of the same units are no growth.
	if err := st.DB().Model(&Deployment{}).Where("id = ?", r.active.ID).Update("placement", pdUnits(1, 1)).Error; err != nil {
		t.Fatal(err)
	}
	moved := strings.ReplaceAll(pdUnits(1, 1), "n1", "n2")
	if err := edit(r.active.ID, func(d *Deployment, _ *DeploymentEdit) { d.Placement = moved }); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("an edit moving the PD units = %v, want ErrTenantDisabled", err)
	}
	if err := st.SetDeploymentReplicaUnits(r.active.ID, ReplicaUnitsPatch{From: pdUnits(1, 1), Placement: moved, NodeIDs: "[]", Replicas: 1}); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("a list of moved units = %v, want ErrTenantDisabled", err)
	}
	if err := st.RollReplica(r.active.ID, "awake-a"); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("a rolling restart's drain = %v, want ErrTenantDisabled", err)
	}
	if err := edit(r.active.ID, func(d *Deployment, _ *DeploymentEdit) { d.Placement = pdUnits(1, 0) }); err != nil {
		t.Fatalf("an edit with fewer PD units = %v, want it served", err)
	}
	// The same unit with its GPUs listed in another order is the same unit.
	pinned := `{"pd":{"mode":"nixl","roles":{"prefill":{"units":[{"node_uuid":"n1","gpus":[0,1]}]},"decode":{"units":[{"node_uuid":"n1"}]}}}}`
	if err := st.DB().Model(&Deployment{}).Where("id = ?", r.active.ID).Update("placement", pinned).Error; err != nil {
		t.Fatal(err)
	}
	if err := edit(r.active.ID, func(d *Deployment, _ *DeploymentEdit) { d.Placement = strings.Replace(pinned, "[0,1]", "[1,0]", 1) }); err != nil {
		t.Fatalf("an edit reordering a unit's GPUs = %v, want it served", err)
	}
	if err := edit(r.active.ID, func(d *Deployment, _ *DeploymentEdit) { d.Placement = strings.Replace(pinned, "[0,1]", "[0,2]", 1) }); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("an edit moving a unit to other GPUs = %v, want ErrTenantDisabled", err)
	}
	if dep, err := tenant.Deployment(r.active.ID); err != nil || dep.ExtraArgs != "--seed 7" || dep.Replicas != 1 {
		t.Fatalf("the edited deployment = %+v %v", dep, err)
	}
}

// A tenant-disabled ordinary multi-node edit treats the two card-index
// spellings as the same placement when they pin the same physical card.
func TestADisabledTenantsRankEditsUseEffectiveCards(t *testing.T) {
	r := newNewWorkRig(t)
	st, tenant := r.st, r.tenant
	if _, err := st.DisableTenant(t.Context(), 2, LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	placementWith := func(pins string) string {
		return `{"tp":2,"units":[{"node_uuid":"leader","followers":[{"node_uuid":"follower",` + pins + `}]}]}`
	}
	for _, tc := range []struct {
		name, before, after string
		wantRefused         bool
	}{
		{"same card through the other spelling", `"gpus":[0]`, `"gpu_indexes":[0]`, false},
		{"move the echoed card", `"gpu_indexes":[0]`, `"gpu_indexes":[1]`, true},
		{"move the manual card", `"gpus":[0]`, `"gpus":[1]`, true},
		{"the same echoed pin listed twice", `"gpu_indexes":[0,0]`, `"gpu_indexes":[0]`, false},
		{"the same manual pin listed twice", `"gpus":[0,0]`, `"gpus":[0]`, false},
		{"unusable manual pins leave the echoed pin", `"gpus":[-1],"gpu_indexes":[1]`, `"gpu_indexes":[1]`, false},
		{"manual card takes precedence over the echo", `"gpus":[0],"gpu_indexes":[1]`, `"gpus":[0],"gpu_indexes":[2]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, after := placementWith(tc.before), placementWith(tc.after)
			if err := st.DB().Model(&Deployment{}).Where("id = ?", r.active.ID).Update("placement", before).Error; err != nil {
				t.Fatal(err)
			}
			read, err := tenant.Deployment(r.active.ID)
			if err != nil {
				t.Fatal(err)
			}
			next := *read
			next.Placement = after
			retired, err := st.EditDeployment(read, readReqs(t, st, read.ID), DeploymentEdit{Next: &next, Apply: EditApplyNone})
			wantPlacement := after
			if tc.wantRefused {
				wantPlacement = before
				if !errors.Is(err, ErrTenantDisabled) {
					t.Errorf("edit error = %v, want ErrTenantDisabled", err)
				}
			} else if err != nil {
				t.Errorf("edit error = %v, want success", err)
			}
			if retired != 0 {
				t.Errorf("edit retired %d instances, want 0", retired)
			}
			got, err := tenant.Deployment(read.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Placement != wantPlacement {
				t.Errorf("stored placement = %s, want %s", got.Placement, wantPlacement)
			}
		})
	}
}

// pdUnits is a PD placement with prefill and decode units on node n1.
func pdUnits(prefill, decode int) string {
	units := func(n int) string {
		out := make([]string, n)
		for i := range out {
			out[i] = `{"node_uuid":"n1"}`
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	return `{"pd":{"mode":"nixl","roles":{"prefill":{"units":` + units(prefill) + `},"decode":{"units":` + units(decode) + `}}}}`
}
