package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

var (
	_ SleepOrderReader = (*store.TenantStore)(nil)
	_ SleepOrderStore  = (*store.Store)(nil)
	_ OrderLock        = (*lifecycle.Orders)(nil)
)

var errSleepDisk = errors.New("disk I/O error")

// sleepWrite and wakeWrite are an order as the store was given it, with the
// timeline entry it writes in the same transaction.
type sleepWrite struct {
	dep   uint
	uuids []string
	level int
	mode  string
	held  bool
	rec   store.EventRecord
}

type wakeWrite struct {
	dep   uint
	uuids []string
	whole bool
	rec   store.WakeRecord
}

// sleepFake is one node with two 24 GiB cards and what runs there: deployment
// 7 of tenant 3, whose replicas a and b each claim 20 GiB of a card of their
// own, and whatever a test adds beside them. It is the lock, the store and
// the unit match of the sleep and wake orders; sleepFakeReader is its view
// from tenant 3. It answers what it does not hold as the store does, with
// store.ErrNotFound.
//
// calls is every step in order; the reads planning judges an order by begin
// with "judge". A step named in errs fails with that error and writes
// nothing. unlocked is every step taken without the lock.
type sleepFake struct {
	deps      map[uint]*store.Deployment
	insts     []store.Instance
	node      store.Node
	model     store.Model
	wokenAt   map[string]time.Time // when the timeline says an instance's wake was ordered
	holds     []string
	hostFree  int64 // of 64 GiB
	sightings lifecycle.WakeSightings

	termPending     bool
	held            bool
	calls, unlocked []string
	errs            map[string]error

	sleeps   []sleepWrite
	wakes    []wakeWrite
	waits    [][]string
	ended    [][]string
	released int
	events   []restartEvent
}

func newSleepFake() *sleepFake {
	f := &sleepFake{
		deps: map[uint]*store.Deployment{}, errs: map[string]error{}, wokenAt: map[string]time.Time{}, hostFree: 60 << 30,
		node: store.Node{ID: 1, UUID: "node-1", Name: "gpu-a", GPUVendor: "nvidia", GPUs: []store.GPU{
			{Index: 0, Vendor: "nvidia", MemoryTotal: 24 << 30}, {Index: 1, Vendor: "nvidia", MemoryTotal: 24 << 30},
		}},
		model: store.Model{ID: 11, WeightBytes: 16 << 30},
	}
	f.addDeployment(7, "chat", 3)
	f.deps[7].Replicas = 2
	f.addInstance("a", 7, 0)
	f.addInstance("b", 7, 1)
	return f
}

func (f *sleepFake) addDeployment(id uint, name string, tenant store.TenantID) {
	f.deps[id] = &store.Deployment{ID: id, TenantID: tenant, Name: name, ModelID: 11, Engine: "vllm", Sleepable: true, Replicas: 1,
		YieldPolicy: yieldpolicy.Never, State: store.DeployActive}
}

// addInstance adds an awake instance of a deployment on a card.
func (f *sleepFake) addInstance(uuid string, dep uint, card int) {
	f.insts = append(f.insts, store.Instance{ID: uint(len(f.insts) + 1), UUID: uuid, TenantID: f.deps[dep].TenantID, DeploymentID: dep, NodeID: 1,
		State: proto.InstRunning, GPUIndexes: fmt.Sprintf("[%d]", card), SleepResidueBytes: 1 << 30, DesiredStateJSON: sleepSpec(0)})
}

func sleepSpec(level int) string {
	return fmt.Sprintf(`{"engine":"vllm","desired_sleep":%d,"memory_claim_bytes":%d}`, level, int64(20<<30))
}

func (f *sleepFake) instance(uuid string) *store.Instance {
	return &f.insts[slices.IndexFunc(f.insts, func(in store.Instance) bool { return in.UUID == uuid })]
}

// asleep puts instances at L2, ordered and reported.
func (f *sleepFake) asleep(uuids ...string) {
	for _, uuid := range uuids {
		in := f.instance(uuid)
		in.DesiredStateJSON, in.SleepLevel = sleepSpec(2), 2
	}
}

// waking gives instances a wake ordered 90 seconds ago that has not landed.
func (f *sleepFake) waking(uuids ...string) {
	for _, uuid := range uuids {
		f.asleep(uuid)
		f.instance(uuid).DesiredStateJSON = sleepSpec(0)
		f.wokenAt[uuid] = time.Now().Add(-90 * time.Second)
	}
}

// neighbour is deployment 8, awake on a's card.
func (f *sleepFake) neighbour(tenant store.TenantID, policy string) {
	f.addDeployment(8, "big", tenant)
	f.deps[8].YieldPolicy = policy
	f.addInstance("n", 8, 0)
}

// pd makes deployment 7 a PD one, a its prefill and b its decode.
func (f *sleepFake) pd() {
	f.deps[7].Placement = `{"pd":{"mode":"vllm-nixl-ucx","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"node-1"}]},"decode":{"tp":1,"units":[{"node_uuid":"node-1"}]}}}}`
	f.instance("a").Role, f.instance("b").Role = "prefill", "decode"
}

func (f *sleepFake) step(name string) error {
	f.calls = append(f.calls, name)
	if !f.held {
		f.unlocked = append(f.unlocked, name)
	}
	return f.errs[name]
}

// wantCalls compares the steps, without the reads planning judges by.
func (f *sleepFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	got := slices.DeleteFunc(slices.Clone(f.calls), func(call string) bool { return strings.HasPrefix(call, "judge ") })
	if !slices.Equal(got, want) {
		t.Fatalf("steps = %q, want %q", got, want)
	}
}

// wantUntouched is that nothing was written and no event recorded.
func (f *sleepFake) wantUntouched(t *testing.T) {
	t.Helper()
	if len(f.sleeps)+len(f.wakes)+len(f.waits)+len(f.ended)+len(f.events)+f.released != 0 {
		t.Fatalf("written: sleeps %v, wakes %v, waits %v, ended %v, events %v, releases %d", f.sleeps, f.wakes, f.waits, f.ended, f.events, f.released)
	}
}

func (f *sleepFake) orders() *SleepOrders {
	return NewSleepOrders(SleepOrderDeps{
		Read: sleepFakeReader{f}, Store: f, Lock: f, TermWait: time.Millisecond, Sightings: &f.sightings,
		HostMemory: func(string) (int64, int64, bool) { return f.hostFree, 64 << 30, true }, Match: f.match,
	})
}

func (f *sleepFake) Lock() func() {
	f.calls = append(f.calls, "lock")
	f.held = true
	return f.unlock
}

func (f *sleepFake) LockForTerm(ctx context.Context) (func(), error) {
	f.calls = append(f.calls, "term lock")
	if f.termPending {
		<-ctx.Done()
		return nil, fmt.Errorf("%w: %w", lifecycle.ErrTermNotReady, ctx.Err())
	}
	f.held = true
	return f.unlock, nil
}

func (f *sleepFake) unlock() {
	f.calls = append(f.calls, "unlock")
	f.held = false
}

func (f *sleepFake) match(dep *store.Deployment, insts []store.Instance) (planning.UnitMatch, error) {
	if err := f.step("match"); err != nil {
		return planning.UnitMatch{}, err
	}
	return planning.DeploymentMatch(f, dep, insts)
}

func (f *sleepFake) deployment(id uint) (*store.Deployment, error) {
	if dep := f.deps[id]; dep != nil {
		out := *dep
		return &out, nil
	}
	return nil, store.ErrNotFound
}

func (f *sleepFake) instancesWhere(keep func(store.Instance) bool) []store.Instance {
	return slices.DeleteFunc(slices.Clone(f.insts), func(in store.Instance) bool { return !keep(in) })
}

func (f *sleepFake) GetDeployment(id uint) (*store.Deployment, error) {
	if err := f.step(fmt.Sprintf("judge deployment %d", id)); err != nil {
		return nil, err
	}
	return f.deployment(id)
}

func (f *sleepFake) GetModel(id uint) (*store.Model, error) {
	if err := f.step(fmt.Sprintf("judge model %d", id)); err != nil {
		return nil, err
	}
	if id != f.model.ID {
		return nil, store.ErrNotFound
	}
	model := f.model
	return &model, nil
}

func (f *sleepFake) NodeByID(id uint) (*store.Node, error) {
	if err := f.step(fmt.Sprintf("judge node %d", id)); err != nil {
		return nil, err
	}
	if id != f.node.ID {
		return nil, store.ErrNotFound
	}
	node := f.node
	return &node, nil
}

func (f *sleepFake) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	if err := f.step(fmt.Sprintf("judge instances %d", depID)); err != nil {
		return nil, err
	}
	return f.instancesWhere(func(in store.Instance) bool { return in.DeploymentID == depID }), nil
}

func (f *sleepFake) InstancesForNode(nodeID uint) ([]store.Instance, error) {
	if err := f.step(fmt.Sprintf("judge node instances %d", nodeID)); err != nil {
		return nil, err
	}
	return f.instancesWhere(func(in store.Instance) bool { return in.NodeID == nodeID }), nil
}

func (f *sleepFake) LatestWakeOrderAt(_ uint, uuids []string, since time.Time) (time.Time, bool, error) {
	if err := f.step("judge wake order " + strings.Join(uuids, " ")); err != nil {
		return time.Time{}, false, err
	}
	var latest time.Time
	for _, uuid := range uuids {
		if at := f.wokenAt[uuid]; at.After(latest) && !at.Before(since) {
			latest = at
		}
	}
	return latest, !latest.IsZero(), nil
}

func (f *sleepFake) WriteSleepOrder(dep *store.Deployment, uuids []string, level int, mode string, held bool, rec store.EventRecord) error {
	if err := f.step(fmt.Sprintf("sleep %d", dep.ID)); err != nil {
		return err
	}
	f.sleeps = append(f.sleeps, sleepWrite{dep.ID, uuids, level, mode, held, rec})
	return nil
}

func (f *sleepFake) OrderYieldSleeps(sleeps []store.YieldSleep) (int, error) {
	for i, s := range sleeps {
		if err := f.step(fmt.Sprintf("sleep %d", s.DeploymentID)); err != nil {
			return i, err
		}
		f.sleeps = append(f.sleeps, sleepWrite{s.DeploymentID, s.Instances, s.Level, s.Mode, s.Held, s.Event})
	}
	return -1, nil
}

func (f *sleepFake) OrderWake(dep *store.Deployment, uuids []string, whole bool, rec store.WakeRecord) error {
	if err := f.step(fmt.Sprintf("wake %d", dep.ID)); err != nil {
		return err
	}
	f.wakes = append(f.wakes, wakeWrite{dep.ID, uuids, whole, rec})
	return nil
}

func (f *sleepFake) MarkWakeWaiting(depID uint, uuids []string, _ time.Time) error {
	if err := f.step(fmt.Sprintf("wait %d", depID)); err != nil {
		return err
	}
	f.waits = append(f.waits, slices.Clone(uuids))
	return nil
}

// EndWakeWaiting writes nothing when it is given no instance.
func (f *sleepFake) EndWakeWaiting(depID uint, uuids []string) error {
	if err := f.step(fmt.Sprintf("end wait %d", depID)); err != nil {
		return err
	}
	if len(uuids) > 0 {
		f.ended = append(f.ended, slices.Clone(uuids))
	}
	return nil
}

// ReleaseSleepHolds answers nil when nothing was held.
func (f *sleepFake) ReleaseSleepHolds(depID uint) ([]string, error) {
	if err := f.step(fmt.Sprintf("release %d", depID)); err != nil {
		return nil, err
	}
	f.released++
	return f.holds, nil
}

func (f *sleepFake) AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any) {
	_ = f.step("event " + code)
	f.events = append(f.events, restartEvent{tenant, deploymentID, kind, code, params})
}

// sleepFakeReader is sleepFake read in tenant 3.
type sleepFakeReader struct{ f *sleepFake }

func (r sleepFakeReader) Deployment(id uint) (*store.Deployment, error) {
	if err := r.f.step(fmt.Sprintf("read %d", id)); err != nil {
		return nil, err
	}
	dep, err := r.f.deployment(id)
	if err != nil || dep.TenantID != 3 {
		return nil, store.ErrNotFound
	}
	return dep, nil
}

func (r sleepFakeReader) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	if err := r.f.step(fmt.Sprintf("instances %d", depID)); err != nil {
		return nil, err
	}
	return r.f.instancesWhere(func(in store.Instance) bool { return in.DeploymentID == depID && in.TenantID == 3 }), nil
}

// sleepRefused is a refusal expected: a product error with its params as the
// wire carries them, or without a code the error is as it is. Ignore names a
// param that depends on the clock.
type sleepRefused struct {
	kind       Kind
	code, text string
	params     string
	ignore     string
	is         error
}

func (want sleepRefused) check(t *testing.T, err error) {
	t.Helper()
	if err == nil || KindOf(err) != want.kind {
		t.Fatalf("err = %v (kind %d), want kind %d", err, KindOf(err), want.kind)
	}
	var product *messages.ProductError
	if want.code == "" {
		if errors.As(err, &product) || !errors.Is(err, want.is) {
			t.Fatalf("err = %v, want %v and no code", err, want.is)
		}
		return
	}
	if !errors.As(err, &product) || product.Code() != want.code || err.Error() != want.text {
		t.Fatalf("err = %#v, want %s %q", err, want.code, want.text)
	}
	params := map[string]any{}
	for key, value := range product.Params() {
		if key != want.ignore {
			params[key] = value
		}
	}
	wantWire(t, params, want.params)
}

// wantWire compares v with the JSON the wire carries it as.
func wantWire(t *testing.T, v any, want string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != want {
		t.Fatalf("wire = %s\nwant   %s", raw, want)
	}
}

func wantSame(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %#v\nwant %#v", got, want)
	}
}

// productParams is the params of the product error err carries.
func productParams(t *testing.T, err error) map[string]any {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Fatalf("err = %v, want a product error", err)
	}
	return product.Params()
}
