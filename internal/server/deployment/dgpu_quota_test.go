package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ DGPUQuotaReader = (*store.TenantStore)(nil)
	_ DGPUQuotaStore  = (*store.Store)(nil)
	_ EverFits        = (*Service)(nil).CheckStoredCanEverFit
)

const quotaTestGiB = int64(1) << 30

// quotaFake is deployment 7 of tenant 3 with an 8 GiB slice, "own", on the
// one 24 GiB card of node 1, beside "neighbour", another deployment's 10 GiB
// slice. A slice claims half a GiB over its limit, so the card has
// 24 - 8.5 - 10.5 = 5 GiB free, and 13.5 GiB with own's claim handed back.
//
// It is what both of the use case's interfaces read (quotaTenantFake and
// quotaStoreFake), and answers what it does not hold as the store does, with
// store.ErrNotFound. calls is every step a refusal must come before, in
// order.
type quotaFake struct {
	dep     store.Deployment
	insts   []store.Instance // the deployment's
	other   []store.Instance // everyone else's on node 1
	reqs    nodelabel.Requirements
	memory  []DGPUMemoryPoint
	calls   []string
	sinceMS int64
	fitted  store.Deployment // what the fit check was asked about
	fitReqs map[string][]string
	event   quotaEvent

	readErr, rereadErr, instancesErr, requirementsErr error
	memoryErr, fitErr, nodeErr, writeErr              error
}

type quotaEvent struct {
	tenant     store.TenantID
	deployment uint
	kind, code string
	params     map[string]any
}

func (f *quotaFake) wrote() bool { return slices.Contains(f.calls, "write") }

func (f *quotaFake) deployment(id uint) (*store.Deployment, error) {
	if id != f.dep.ID {
		return nil, store.ErrNotFound
	}
	dep := f.dep
	return &dep, nil
}

func (f *quotaFake) instances(depID uint) []store.Instance {
	if depID != f.dep.ID {
		return nil
	}
	return slices.Clone(f.insts)
}

// quotaTenantFake is the tenant's side of a quotaFake.
type quotaTenantFake struct{ f *quotaFake }

func (r quotaTenantFake) Deployment(id uint) (*store.Deployment, error) {
	if r.f.readErr != nil {
		return nil, r.f.readErr
	}
	if r.f.rereadErr != nil && r.f.wrote() {
		return nil, r.f.rereadErr
	}
	return r.f.deployment(id)
}

func (r quotaTenantFake) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	if r.f.instancesErr != nil {
		return nil, r.f.instancesErr
	}
	return r.f.instances(depID), nil
}

func (r quotaTenantFake) DeploymentRequirements(uint) (nodelabel.Requirements, error) {
	return r.f.reqs, r.f.requirementsErr
}

// quotaStoreFake is the store's side of a quotaFake. The embedded nil reader
// stands for the reads a quota change makes none of.
type quotaStoreFake struct {
	planning.QuotaRoomReader
	f *quotaFake
}

func (s quotaStoreFake) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	return s.f.instances(depID), nil
}

func (s quotaStoreFake) InstancesForNode(nodeID uint) ([]store.Instance, error) {
	if nodeID != 1 {
		return nil, nil
	}
	return append(s.f.instances(s.f.dep.ID), s.f.other...), nil
}

func (s quotaStoreFake) GetDeployment(id uint) (*store.Deployment, error) { return s.f.deployment(id) }

func (s quotaStoreFake) GetModel(uint) (*store.Model, error) { return nil, store.ErrNotFound }

func (s quotaStoreFake) NodeByID(id uint) (*store.Node, error) {
	if s.f.nodeErr != nil {
		return nil, s.f.nodeErr
	}
	if id != 1 {
		return nil, store.ErrNotFound
	}
	return &store.Node{ID: 1, UUID: "node-1", Name: "gpu-a", GPUs: []store.GPU{{Index: 0, MemoryTotal: 24 * quotaTestGiB}}}, nil
}

func (s quotaStoreFake) DeploymentPolicy() store.DeploymentPolicy { return store.DeploymentPolicy{} }

func (s quotaStoreFake) SetDeploymentDGPUQuota(id uint, vramLimitBytes int64, live []string) error {
	s.f.calls = append(s.f.calls, "write")
	if s.f.writeErr != nil {
		return s.f.writeErr
	}
	if id != s.f.dep.ID {
		return store.ErrNotFound
	}
	s.f.dep.VRAMLimitBytes = vramLimitBytes
	for i := range s.f.insts {
		if !slices.Contains(live, s.f.insts[i].UUID) {
			continue
		}
		spec, err := s.f.insts[i].DesiredState()
		if err != nil {
			return err
		}
		spec.VRAMLimitBytes = vramLimitBytes
		raw, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		s.f.insts[i].DesiredStateJSON = string(raw)
	}
	return nil
}

func (s quotaStoreFake) AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any) {
	s.f.calls = append(s.f.calls, "event")
	s.f.event = quotaEvent{tenant: tenant, deployment: deploymentID, kind: kind, code: code, params: params}
}

// quotaSlice is a running instance on card 0 of node 1 under a limit of
// limitGiB, changed by edit when there is one.
func quotaSlice(t *testing.T, uuid string, limitGiB int64, edit func(*store.Instance, *proto.InstanceDesiredState)) store.Instance {
	t.Helper()
	inst := store.Instance{UUID: uuid, DeploymentID: 7, NodeID: 1, State: proto.InstRunning, GPUIndexes: "[0]"}
	spec := proto.InstanceDesiredState{UUID: uuid, Engine: "vllm", VRAMLimitBytes: limitGiB * quotaTestGiB, PartitionBackend: accelerator.BackendNVIDIALogical}
	if edit != nil {
		edit(&inst, &spec)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	inst.DesiredStateJSON = string(raw)
	return inst
}

func newQuotaFake(t *testing.T) *quotaFake {
	t.Helper()
	return &quotaFake{
		dep:   store.Deployment{ID: 7, TenantID: 3, Engine: "vllm", Replicas: 1, VRAMLimitBytes: 8 * quotaTestGiB},
		insts: []store.Instance{quotaSlice(t, "own", 8, nil)},
		other: []store.Instance{quotaSlice(t, "neighbour", 10, func(in *store.Instance, _ *proto.InstanceDesiredState) { in.DeploymentID = 8 })},
		reqs:  nodelabel.Requirements{"zone": {"a"}},
	}
}

func (f *quotaFake) quotas() *DGPUQuotas {
	memory := func(sinceMS int64) ([]DGPUMemoryPoint, error) {
		f.calls = append(f.calls, "memory")
		f.sinceMS = sinceMS
		return f.memory, f.memoryErr
	}
	fits := func(_ context.Context, dep *store.Deployment, reqs map[string][]string) error {
		f.calls = append(f.calls, "fit")
		f.fitted, f.fitReqs = *dep, reqs
		return f.fitErr
	}
	return NewDGPUQuotas(quotaTenantFake{f}, quotaStoreFake{f: f}, memory, fits)
}

func (f *quotaFake) change(t *testing.T, limitGiB float64) (*DGPUQuotaChange, error) {
	t.Helper()
	quota, err := f.quotas().Of(f.dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	return quota.Change(t.Context(), dto.DeploymentDGPUQuotaRequest{VRAMLimitGiB: limitGiB})
}

// Every refusal carries its Kind, code and params, and writes nothing. A
// change wrong in two ways is refused for the first of them.
func TestARefusedDGPUQuotaWritesNothing(t *testing.T) {
	invalidValue := func(value float64) map[string]any {
		return map[string]any{"field": "vram_limit_gib", "value": value}
	}
	neverFits := messages.NewProductError(messages.ErrorDeploymentNeverFits, "no node could run it", map[string]any{"nodes": 1})
	for _, tc := range []struct {
		name   string
		edit   func(*quotaFake)
		limit  float64
		kind   Kind
		code   string
		params map[string]any
		calls  []string
	}{
		{"being deleted", func(f *quotaFake) { f.dep.State = store.DeployDeleting }, 12, KindConflict, messages.ErrorDeploymentDeleting, nil, nil},
		{"deleting before whole cards", func(f *quotaFake) { f.dep.State, f.dep.VRAMLimitBytes = store.DeployDeleting, 0 }, 12, KindConflict, messages.ErrorDeploymentDeleting, nil, nil},
		{"whole cards", func(f *quotaFake) { f.dep.VRAMLimitBytes = 0 }, 12, KindInvalid, messages.ErrorDGPUQuotaNotPartitioned, nil, nil},
		{"whole cards before shape", func(f *quotaFake) { f.dep.VRAMLimitBytes, f.dep.NNodes = 0, 2 }, 12, KindInvalid, messages.ErrorDGPUQuotaNotPartitioned, nil, nil},
		{"multi-node", func(f *quotaFake) { f.dep.NNodes = 2 }, 12, KindInvalid, messages.ErrorDGPUQuotaNotEditable, map[string]any{"shape": "multi_node"}, nil},
		{"PD", func(f *quotaFake) { f.dep.Placement = scheduleTestPD }, 12, KindInvalid, messages.ErrorDGPUQuotaNotEditable, map[string]any{"shape": "pd"}, nil},
		{"PD over several nodes", func(f *quotaFake) { f.dep.Placement, f.dep.NNodes = scheduleTestPD, 2 }, 12, KindInvalid, messages.ErrorDGPUQuotaNotEditable, map[string]any{"shape": "pd"}, nil},
		{"shape before value", func(f *quotaFake) { f.dep.NNodes = 2 }, 0, KindInvalid, messages.ErrorDGPUQuotaNotEditable, map[string]any{"shape": "multi_node"}, nil},
		{"zero", nil, 0, KindInvalid, messages.ErrorDGPUQuotaInvalid, invalidValue(0), nil},
		{"negative", nil, -4, KindInvalid, messages.ErrorDGPUQuotaInvalid, invalidValue(-4), nil},
		{"over 1 PiB", nil, 1<<20 + 1, KindInvalid, messages.ErrorDGPUQuotaInvalid, invalidValue(1<<20 + 1), nil},
		{"no node could run it", func(f *quotaFake) { f.fitErr = neverFits }, 80, KindInvalid, messages.ErrorDeploymentNeverFits, map[string]any{"nodes": 1}, []string{"fit"}},
		// 14.26 GiB claims 14.76, of 13.5 GiB; both named to one decimal.
		{"no room on the card", nil, 14.26, KindConflict, messages.ErrorDGPUQuotaNoRoom, map[string]any{"node": "gpu-a", "gpu": 0, "free_gib": 13.5, "need_gib": 14.8}, []string{"fit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaFake(t)
			if tc.edit != nil {
				tc.edit(f)
			}
			change, err := f.change(t, tc.limit)
			var product *messages.ProductError
			if change != nil || KindOf(err) != tc.kind || !errors.As(err, &product) {
				t.Fatalf("change = %+v, %v (kind %d); want a refusal of kind %d", change, err, KindOf(err), tc.kind)
			}
			if product.Code() != tc.code || !reflect.DeepEqual(product.Params(), tc.params) {
				t.Fatalf("refused with %s %v, want %s %v", product.Code(), product.Params(), tc.code, tc.params)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Fatalf("steps = %v, want %v", f.calls, tc.calls)
			}
		})
	}
	t.Run("not a number", func(t *testing.T) {
		f := newQuotaFake(t)
		_, err := f.change(t, math.NaN())
		if KindOf(err) != KindInvalid || !containsProductCode(err, messages.ErrorDGPUQuotaInvalid) || len(f.calls) != 0 {
			t.Fatalf("NaN = %v (kind %d), steps %v", err, KindOf(err), f.calls)
		}
	})
}

// Any failure to read the deployment is that it does not exist, before the
// change is read.
func TestDGPUQuotaOfAMissingDeployment(t *testing.T) {
	f := newQuotaFake(t)
	if quota, err := f.quotas().Of(99); quota != nil || KindOf(err) != KindNotFound || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing = %v, %v (kind %d)", quota, err, KindOf(err))
	}
	f.readErr = errors.New("disk I/O error")
	if quota, err := f.quotas().Of(7); quota != nil || KindOf(err) != KindNotFound || !errors.Is(err, f.readErr) {
		t.Fatalf("unreadable = %v, %v (kind %d)", quota, err, KindOf(err))
	}
}

// A failure of a step is the server's own, whatever the step answered, and
// ends the change there: nothing is written after a failed read, and no
// event after a failed write.
func TestDGPUQuotaStepFailures(t *testing.T) {
	boom := errors.New("disk I/O error")
	for _, tc := range []struct {
		name  string
		edit  func(*quotaFake)
		limit float64
		kind  Kind
		is    error
		calls []string
	}{
		{"placement", func(f *quotaFake) { f.dep.Placement = `{"pd":` }, 12, KindInternal, nil, nil},
		{"instances", func(f *quotaFake) { f.instancesErr = boom }, 12, KindInternal, boom, nil},
		{"held memory", func(f *quotaFake) { f.memoryErr = boom }, 4, KindInternal, boom, []string{"memory"}},
		{"requirements", func(f *quotaFake) { f.requirementsErr = boom }, 12, KindInternal, boom, nil},
		{"fit check", func(f *quotaFake) { f.fitErr = boom }, 12, KindInternal, boom, []string{"fit"}},
		{"fit check naming a wrong request", func(f *quotaFake) { f.fitErr = invalid(boom) }, 12, KindInternal, boom, []string{"fit"}},
		{"room", func(f *quotaFake) { f.nodeErr = boom }, 12, KindInternal, boom, []string{"fit"}},
		{"write", func(f *quotaFake) { f.writeErr = boom }, 12, KindInternal, boom, []string{"fit", "write"}},
		{"deleted before the write", func(f *quotaFake) { f.writeErr = store.ErrNotFound }, 12, KindNotFound, store.ErrNotFound, []string{"fit", "write"}},
		{"read after the write", func(f *quotaFake) { f.rereadErr = boom }, 12, KindInternal, boom, []string{"fit", "write", "event"}},
		{"deleted after the write", func(f *quotaFake) { f.rereadErr = store.ErrNotFound }, 12, KindInternal, store.ErrNotFound, []string{"fit", "write", "event"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaFake(t)
			tc.edit(f)
			change, err := f.change(t, tc.limit)
			if change != nil || err == nil || KindOf(err) != tc.kind || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("change = %+v, %v (kind %d); want kind %d", change, err, KindOf(err), tc.kind)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Fatalf("steps = %v, want %v", f.calls, tc.calls)
			}
		})
	}
}

// An accepted change is checked as the deployment would be under it, written,
// and only then recorded, under the deployment's own tenant; the answer is
// the deployment as written.
func TestDGPUQuotaChangeIsWrittenThenRecorded(t *testing.T) {
	f := newQuotaFake(t)
	// 13 GiB claims exactly the 13.5 GiB the card has for it.
	change, err := f.change(t, 13)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls, []string{"fit", "write", "event"}) {
		t.Fatalf("steps = %v", f.calls)
	}
	if change.Deployment.VRAMLimitBytes != 13*quotaTestGiB || !slices.Equal(change.Live, []string{"own"}) || change.Pending == nil || len(change.Pending) != 0 {
		t.Fatalf("change = %+v", change)
	}
	if f.fitted.ID != 7 || f.fitted.VRAMLimitBytes != 13*quotaTestGiB || !reflect.DeepEqual(f.fitReqs, map[string][]string{"zone": {"a"}}) {
		t.Fatalf("fit checked %+v with %v", f.fitted, f.fitReqs)
	}
	if spec, err := f.insts[0].DesiredState(); err != nil || spec.VRAMLimitBytes != 13*quotaTestGiB {
		t.Fatalf("instance limit = %d, %v", spec.VRAMLimitBytes, err)
	}
	want := quotaEvent{tenant: 3, deployment: 7, kind: store.EventKindSchedule, code: store.EventDeploymentDGPUQuotaChanged,
		params: map[string]any{"from_bytes": 8 * quotaTestGiB, "to_bytes": 13 * quotaTestGiB, "live": 1, "pending": 0}}
	if !reflect.DeepEqual(f.event, want) {
		t.Fatalf("event = %+v, want %+v", f.event, want)
	}
}

// The limit the deployment and its instances already have is neither
// checked, written nor recorded, even where an instance waits for a restart.
func TestAnUnchangedDGPUQuotaWritesNothing(t *testing.T) {
	f := newQuotaFake(t)
	f.insts = append(f.insts, quotaSlice(t, "restart", 6, func(_ *store.Instance, spec *proto.InstanceDesiredState) {
		spec.PartitionBackend = accelerator.BackendPPULogical
	}))
	change, err := f.change(t, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("steps = %v", f.calls)
	}
	want := []dto.DGPUQuotaPending{{InstanceUUID: "restart", Reason: quotaPendingBackend}}
	if change.Deployment.VRAMLimitBytes != 8*quotaTestGiB || change.Live == nil || len(change.Live) != 0 || !reflect.DeepEqual(change.Pending, want) {
		t.Fatalf("change = %+v", change)
	}

	// An instance still under an older limit takes it.
	f.insts, f.other = []store.Instance{quotaSlice(t, "own", 8, nil), quotaSlice(t, "behind", 6, nil)}, nil
	if change, err = f.change(t, 8); err != nil || !slices.Equal(change.Live, []string{"behind"}) || !f.wrote() {
		t.Fatalf("change = %+v, %v; steps %v", change, err, f.calls)
	}
}

// Which instances take a limit of 8 GiB in place, and why the others wait.
func TestDGPUQuotaOutcomes(t *testing.T) {
	type edit = func(*store.Instance, *proto.InstanceDesiredState)
	state := func(s string) edit { return func(in *store.Instance, _ *proto.InstanceDesiredState) { in.State = s } }
	backend := func(id string) edit {
		return func(_ *store.Instance, spec *proto.InstanceDesiredState) { spec.PartitionBackend = id }
	}
	pending := func(reason string, used int64) *dto.DGPUQuotaPending {
		return &dto.DGPUQuotaPending{InstanceUUID: "own", Reason: reason, UsedBytes: used}
	}
	held := func(bytes int64) []DGPUMemoryPoint { return []DGPUMemoryPoint{{InstanceUUID: "own", Bytes: bytes}} }
	for _, tc := range []struct {
		name     string
		limitGiB int64 // the instance's own
		edit     edit
		memory   []DGPUMemoryPoint
		live     bool
		pending  *dto.DGPUQuotaPending
		asked    bool // what the instances hold was read
	}{
		{name: "raised", limitGiB: 6, live: true},
		{name: "raised while starting", limitGiB: 6, edit: state(proto.InstStarting), live: true},
		{name: "raised while ordered to sleep", limitGiB: 6, edit: func(_ *store.Instance, spec *proto.InstanceDesiredState) { spec.DesiredSleep = 1 }, live: true},
		{name: "at the limit", limitGiB: 8},
		{name: "raised on the default backend", limitGiB: 6, edit: backend(""), live: true},
		{name: "raised on a start-time backend", limitGiB: 6, edit: backend(accelerator.BackendPPULogical), pending: pending("backend", 0)},
		{name: "at the limit on a start-time backend", limitGiB: 8, edit: backend(accelerator.BackendPPULogical), pending: pending("backend", 0)},
		{name: "unknown backend", limitGiB: 6, edit: backend("no-such-backend"), pending: pending("backend", 0)},
		{name: "stopped", limitGiB: 6, edit: state(proto.InstStopped)},
		{name: "failed", limitGiB: 6, edit: state(proto.InstFailed)},
		{name: "pending removal", limitGiB: 6, edit: state(proto.InstPendingRemoval)},
		{name: "removing", limitGiB: 6, edit: state(proto.InstRemoving)},
		{name: "whole card", limitGiB: 0},
		{name: "lowered, ordered to sleep", limitGiB: 12, edit: func(_ *store.Instance, spec *proto.InstanceDesiredState) { spec.DesiredSleep = 1 }, pending: pending("asleep", 0)},
		{name: "lowered, still asleep", limitGiB: 12, edit: func(in *store.Instance, _ *proto.InstanceDesiredState) { in.SleepLevel = 1 }, pending: pending("asleep", 0)},
		{name: "lowered while starting", limitGiB: 12, edit: state(proto.InstStarting), pending: pending("starting", 0)},
		{name: "lowered, nothing reported", limitGiB: 12, pending: pending("no_usage", 0), asked: true},
		{name: "lowered, holds more", limitGiB: 12, memory: held(8*quotaTestGiB + 1), pending: pending("in_use", 8*quotaTestGiB+1), asked: true},
		{name: "lowered, holds as much", limitGiB: 12, memory: held(8 * quotaTestGiB), live: true, asked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaFake(t)
			f.memory = tc.memory
			live, waiting, err := f.quotas().outcomes([]store.Instance{quotaSlice(t, "own", tc.limitGiB, tc.edit)}, 8*quotaTestGiB)
			if err != nil {
				t.Fatal(err)
			}
			wantLive, wantWaiting := []string{}, []dto.DGPUQuotaPending{}
			if tc.live {
				wantLive = append(wantLive, "own")
			}
			if tc.pending != nil {
				wantWaiting = append(wantWaiting, *tc.pending)
			}
			if !reflect.DeepEqual(live, wantLive) || !reflect.DeepEqual(waiting, wantWaiting) {
				t.Fatalf("live %v, pending %+v; want %v, %+v", live, waiting, wantLive, wantWaiting)
			}
			if asked := len(f.calls) > 0; asked != tc.asked {
				t.Fatalf("read what the instances hold = %v, want %v", asked, tc.asked)
			}
		})
	}

	t.Run("no desired state", func(t *testing.T) {
		live, waiting, err := newQuotaFake(t).quotas().outcomes([]store.Instance{{UUID: "own", State: proto.InstRunning}}, 8*quotaTestGiB)
		if err != nil || len(live) != 0 || len(waiting) != 0 {
			t.Fatalf("live %v, pending %+v, %v", live, waiting, err)
		}
	})
	t.Run("several lowered read the reports once", func(t *testing.T) {
		f := newQuotaFake(t)
		f.memory = []DGPUMemoryPoint{{InstanceUUID: "a", Bytes: quotaTestGiB}, {InstanceUUID: "b", Bytes: quotaTestGiB}}
		live, _, err := f.quotas().outcomes([]store.Instance{quotaSlice(t, "a", 12, nil), quotaSlice(t, "b", 12, nil)}, 8*quotaTestGiB)
		if err != nil || !slices.Equal(live, []string{"a", "b"}) || !slices.Equal(f.calls, []string{"memory"}) {
			t.Fatalf("live %v, %v; steps %v", live, err, f.calls)
		}
	})
}

// An instance holds what its fullest card reports, over the last two
// minutes; a report that names no instance counts for none.
func TestDGPUQuotaHeldMemory(t *testing.T) {
	f := newQuotaFake(t)
	f.memory = []DGPUMemoryPoint{
		{InstanceUUID: "a", Bytes: 3}, {InstanceUUID: "a", Bytes: 5}, {InstanceUUID: "a", Bytes: 4},
		{InstanceUUID: "", Bytes: 9}, {InstanceUUID: "idle", Bytes: 0},
	}
	before := time.Now().Add(-2 * time.Minute).UnixMilli()
	held, err := f.quotas().held()
	after := time.Now().Add(-2 * time.Minute).UnixMilli()
	if err != nil || !reflect.DeepEqual(held, map[string]int64{"a": 5, "idle": 0}) {
		t.Fatalf("held = %v, %v", held, err)
	}
	if f.sinceMS < before || f.sinceMS > after {
		t.Fatalf("read reports since %d, want within [%d, %d]", f.sinceMS, before, after)
	}
}
