package planning

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelcache"
	"gpuworks.ai/gpuworks/internal/server/sleep"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
	"gpuworks.ai/gpuworks/pkg/modelrepo"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// Compile-time guarantees that *store.Store satisfies every narrow interface
// in planning without needing an adapter.
var (
	_ PullSourceRulesReader     = (*store.Store)(nil)
	_ SourceAuthReader          = (*store.Store)(nil)
	_ ImagePullPlanReader       = (*store.Store)(nil)
	_ SyncPeersReader           = (*store.Store)(nil)
	_ CatalogKVReader           = (*store.Store)(nil)
	_ catalogSelectionKVReader  = (*store.Store)(nil)
	_ StorageNodesReader        = (*store.Store)(nil)
	_ CachePlanReader           = (*store.Store)(nil)
	_ modelFileAtReader         = (*store.Store)(nil)
	_ storageAdmissionReader    = (*store.Store)(nil)
	_ DeploymentInstancesReader = (*store.Store)(nil)
	_ ResidueReader             = (*store.Store)(nil)
	_ GPUAllocationsReader      = (*store.Store)(nil)
	_ NodeSnapshotReader        = (*store.Store)(nil)
	_ FleetAllocationsReader    = (*store.Store)(nil)
	_ FleetCardsReader          = (*store.Store)(nil)
	_ SharingDeploymentsReader  = (*store.Store)(nil)
	_ HeldGPUsReader            = (*store.Store)(nil)
	_ QuotaRoomReader           = (*store.Store)(nil)
	_ SleepLevelReader          = (*store.Store)(nil)
	_ SleepOrderStore           = (*store.Store)(nil)
	_ WakeAdmissionReader       = (*store.Store)(nil)
	_ DeploymentMatchReader     = (*store.Store)(nil)
	_ OrderWakeStore            = (*store.Store)(nil)
	_ YieldTargetsReader        = (*store.Store)(nil)
	_ launchYieldReader         = (*store.Store)(nil)
	_ launchHeldReader          = (*store.Store)(nil)
	_ EvaluateReader            = (*store.Store)(nil)
	_ LaunchPlanReader          = (*store.Store)(nil)
	_ UnitSuggestReader         = (*store.Store)(nil)
	_ UnitSuggestListReader     = (*store.Store)(nil)
	_ UnitSuggestSnapshotReader = (*store.Store)(nil)
	_ ScalingStore              = (*store.Store)(nil)
)

type fakeSourceAuthReader struct {
	auths []proto.SourceAuth
	err   error
}

func (f fakeSourceAuthReader) SourceAuths() ([]proto.SourceAuth, error) {
	return f.auths, f.err
}

func TestModelLoginsDBFree(t *testing.T) {
	var typedNil *store.Store
	if got := ModelLogins(typedNil); got != nil {
		t.Fatalf("typed nil store: got %v, want nil", got)
	}
	if got := ModelLogins(nil); got != nil {
		t.Fatalf("nil reader: got %v, want nil", got)
	}
	got := ModelLogins(fakeSourceAuthReader{auths: []proto.SourceAuth{
		{Host: "huggingface.co", Username: "u1", Secret: "s1"},
	}})
	if len(got) != 1 || got[0].Host != "huggingface.co" || got[0].Secret != "s1" {
		t.Fatalf("logins = %+v", got)
	}
	if got := ModelLogins(fakeSourceAuthReader{err: errors.New("boom")}); got != nil {
		t.Fatalf("error reader: got %v, want nil", got)
	}
}

type fakePullRulesReader struct {
	rules []store.PullSourceRuleSpec
	err   error
}

func (f fakePullRulesReader) PullSourceRules() ([]store.PullSourceRuleSpec, error) {
	return f.rules, f.err
}

func TestServerFetchCandidatesDBFree(t *testing.T) {
	reader := fakePullRulesReader{rules: []store.PullSourceRuleSpec{
		{
			Match: "https://huggingface.co", ControlPlane: true, AllowUpstream: true,
			Endpoints: []string{"https://hf-mirror.example"},
		},
	}}
	got, err := ServerFetchCandidates(reader, modelrepo.SourceHF, "")
	if err != nil {
		t.Fatalf("ServerFetchCandidates: %v", err)
	}
	if len(got) != 2 || got[0] != "https://hf-mirror.example" || got[1] != "https://huggingface.co" {
		t.Fatalf("candidates = %v", got)
	}

	forbid := fakePullRulesReader{rules: []store.PullSourceRuleSpec{
		{Match: "https://huggingface.co", ControlPlane: true, AllowUpstream: false},
	}}
	_, err = ServerFetchCandidates(forbid, modelrepo.SourceHF, "")
	var pe *messages.ProductError
	if !errors.As(err, &pe) || pe.Code() != messages.ErrorModelMetadataForbidden {
		t.Fatalf("expected ErrorModelMetadataForbidden, got %v", err)
	}
}

type fakeCatalogKVReader struct {
	byID      map[uint]*store.InferenceModel
	byModelID map[string]*store.InferenceModel
	weightIdx map[string]uint
}

func (f fakeCatalogKVReader) InferenceModelByID(id uint) (*store.InferenceModel, error) {
	if m, ok := f.byID[id]; ok {
		return m, nil
	}
	return nil, store.ErrNotFound
}

func (f fakeCatalogKVReader) InferenceModelByModelID(modelID string) (*store.InferenceModel, error) {
	if m, ok := f.byModelID[modelID]; ok {
		return m, nil
	}
	return nil, store.ErrNotFound
}

func (f fakeCatalogKVReader) WeightRepoIndex(_ func([]store.InferenceSpecWeightSources) map[string]uint) (map[string]uint, error) {
	return f.weightIdx, nil
}

func TestCatalogKVBytesPerTokenDBFree(t *testing.T) {
	reader := fakeCatalogKVReader{
		byID: map[uint]*store.InferenceModel{
			7: {ID: 7, KVBytesPerToken: `{"vllm":131072,"sglang":65536}`},
		},
		byModelID: map[string]*store.InferenceModel{
			"org/direct": {ID: 1, KVBytesPerToken: `{"vllm":262144}`},
		},
		weightIdx: map[string]uint{"org/quant": 7},
	}
	if got := CatalogKVBytesPerToken(reader, nil, &store.Model{SourceID: "org/direct"}, "vllm"); got != 262144 {
		t.Fatalf("direct lookup = %d, want 262144", got)
	}
	if got := CatalogKVBytesPerToken(reader, nil, &store.Model{SourceID: "org/quant"}, "sglang"); got != 65536 {
		t.Fatalf("index fallback = %d, want 65536", got)
	}
	var typedNil *store.Store
	if got := CatalogKVBytesPerToken(typedNil, nil, &store.Model{SourceID: "org/direct"}, "vllm"); got != 0 {
		t.Fatalf("typed nil = %d, want 0", got)
	}
}

type fakeStorageNodesReader struct {
	ready []uint
	nodes map[uint]*store.Node
}

func (f fakeStorageNodesReader) ReadyStorageNodes(uint, bool) ([]uint, error) {
	return f.ready, nil
}

func (f fakeStorageNodesReader) NodeByID(id uint) (*store.Node, error) {
	if n, ok := f.nodes[id]; ok {
		return n, nil
	}
	return nil, store.ErrNotFound
}

func TestPickStorageNodeDBFree(t *testing.T) {
	n1 := &store.Node{ID: 1, UUID: "n1", Name: "node-1"}
	n2 := &store.Node{ID: 2, UUID: "n2", Name: "node-2"}
	reader := fakeStorageNodesReader{ready: []uint{1, 2}, nodes: map[uint]*store.Node{1: n1, 2: n2}}
	storage := &store.Storage{ID: 9, Name: "shared-nfs"}

	picked, err := PickStorageNode(reader, func(uuid string) bool { return uuid == "n2" }, storage, true, nil)
	if err != nil || picked.ID != 2 {
		t.Fatalf("picked = %v, err = %v", picked, err)
	}

	_, err = PickStorageNode(reader, func(string) bool { return false }, storage, true, nil)
	var pe *messages.ProductError
	if !errors.As(err, &pe) || pe.Code() != messages.ErrorStorageNotWritable {
		t.Fatalf("write refusal = %v", err)
	}
	_, err = PickStorageNode(reader, func(string) bool { return false }, storage, false, nil)
	if !errors.As(err, &pe) || pe.Code() != messages.ErrorStorageUnavailableOnNode {
		t.Fatalf("read refusal = %v", err)
	}
}

type fakeLedgerReader struct {
	nodeInsts map[uint][]store.Instance
	depInsts  map[uint][]store.Instance
	deps      map[uint]*store.Deployment
	models    map[uint]*store.Model
	nodes     map[uint]*store.Node
	policy    store.DeploymentPolicy
	topo      *topoparse.Topology
}

func (f fakeLedgerReader) InstancesForNode(nodeID uint) ([]store.Instance, error) {
	return f.nodeInsts[nodeID], nil
}

func (f fakeLedgerReader) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	return f.depInsts[depID], nil
}

func (f fakeLedgerReader) GetDeployment(id uint) (*store.Deployment, error) {
	if d, ok := f.deps[id]; ok {
		return d, nil
	}
	return nil, store.ErrNotFound
}

func (f fakeLedgerReader) GetModel(id uint) (*store.Model, error) {
	if m, ok := f.models[id]; ok {
		return m, nil
	}
	return nil, store.ErrNotFound
}

func (f fakeLedgerReader) NodeByID(id uint) (*store.Node, error) {
	if n, ok := f.nodes[id]; ok {
		return n, nil
	}
	return nil, store.ErrNotFound
}

func (f fakeLedgerReader) DeploymentPolicy() store.DeploymentPolicy { return f.policy }
func (f fakeLedgerReader) NodeTopologyJSON(uint) string {
	if f.topo == nil {
		return ""
	}
	b, _ := json.Marshal(f.topo)
	return string(b)
}

func TestLedgerAndQuotaRoomDBFree(t *testing.T) {
	const gib = int64(1 << 30)
	node := &store.Node{
		ID: 1, UUID: "node-1", Name: "gpu-a",
		GPUs: []store.GPU{
			{Index: 0, Name: "RTX 4090", MemoryTotal: 24 * gib},
			{Index: 1, Name: "RTX 4090", MemoryTotal: 24 * gib},
		},
	}
	sleepSpec, _ := json.Marshal(proto.InstanceDesiredState{Engine: "vllm", DesiredSleep: 1})
	sliceSpec, _ := json.Marshal(proto.InstanceDesiredState{Engine: "vllm", VRAMLimitBytes: 10 * gib, MemoryClaimBytes: 10 * gib})

	asleepInst := store.Instance{
		UUID: "inst-asleep", DeploymentID: 10, NodeID: 1, State: proto.InstRunning,
		GPUIndexes: "[0]", SleepLevel: 1, SleepResidueBytes: 2 * gib, DesiredStateJSON: string(sleepSpec),
	}
	sliceInst := store.Instance{
		UUID: "inst-slice", DeploymentID: 20, NodeID: 1, State: proto.InstRunning,
		GPUIndexes: "[1]", DesiredStateJSON: string(sliceSpec),
	}

	reader := fakeLedgerReader{
		nodeInsts: map[uint][]store.Instance{1: {asleepInst, sliceInst}},
		depInsts:  map[uint][]store.Instance{10: {asleepInst}, 20: {sliceInst}},
		deps: map[uint]*store.Deployment{
			10: {ID: 10, Name: "dep-sleep", ModelID: 1},
			20: {ID: 20, Name: "dep-slice", ModelID: 1},
		},
		models: map[uint]*store.Model{1: {ID: 1, WeightBytes: 14 * gib, Dtype: "bf16"}},
		nodes:  map[uint]*store.Node{1: node},
	}

	allocs := GPUAllocations(reader, node)
	if allocs[0].AllocatedBytes != 0 || allocs[0].SleepingBytes != 2*gib {
		t.Fatalf("gpu0 alloc = %+v, want awake=0 sleeping=2GiB", allocs[0])
	}
	if allocs[1].AllocatedBytes != 10*gib || allocs[1].WholeGPUAllocated {
		t.Fatalf("gpu1 alloc = %+v, want awake=10GiB slice", allocs[1])
	}

	snap := NodeSnapshot(reader, node, true, "")
	if len(snap.GPUs) != 2 || snap.GPUs[0].SleepingBytes != 2*gib || snap.GPUs[1].AllocatedBytes != 10*gib {
		t.Fatalf("snapshot = %+v", snap.GPUs)
	}

	occupants := GPUOccupants(reader, node)
	if len(occupants[0]) != 1 || !occupants[0][0].Asleep || occupants[0][0].ResidueBytes != 2*gib {
		t.Fatalf("occupants[0] = %+v", occupants[0])
	}

	// QuotaRoom: expanding 10GiB slice to 18GiB fits on a 24GiB card; 30GiB does not.
	shortfall, err := QuotaRoom(reader, reader.deps[20], 18*gib, []string{"inst-slice"})
	if err != nil || shortfall != nil {
		t.Fatalf("18GiB quota room: shortfall=%+v err=%v", shortfall, err)
	}
	shortfall, err = QuotaRoom(reader, reader.deps[20], 30*gib, []string{"inst-slice"})
	if err != nil || shortfall == nil || shortfall.GPUIndex != 1 {
		t.Fatalf("30GiB quota room: shortfall=%+v err=%v", shortfall, err)
	}

	// Typed nil safety on ledger entrypoints.
	var typedNil *store.Store
	if got := GPUAllocations(typedNil, node); len(got) != 0 {
		t.Fatalf("typed nil GPUAllocations = %+v", got)
	}
	if got := GPUOccupants(typedNil, node); len(got) != 0 {
		t.Fatalf("typed nil GPUOccupants = %+v", got)
	}
	if got := NodeSnapshot(typedNil, node, true, ""); len(got.GPUs) != 2 || got.Topology != nil {
		t.Fatalf("typed nil NodeSnapshot = %+v", got)
	}
}

type fakeHeldGPUsReader struct {
	awake    map[uint]map[int]bool
	sleepers []store.Instance
	sharing  []store.Deployment
}

func (f fakeHeldGPUsReader) AwakeGPUHolders() (map[uint]map[int]bool, error) {
	out := make(map[uint]map[int]bool, len(f.awake))
	for nid, gpus := range f.awake {
		cp := make(map[int]bool, len(gpus))
		for gi, v := range gpus {
			cp[gi] = v
		}
		out[nid] = cp
	}
	return out, nil
}
func (f fakeHeldGPUsReader) SleepingGPUHolders() ([]store.Instance, error)   { return f.sleepers, nil }
func (f fakeHeldGPUsReader) SharingDeployments() ([]store.Deployment, error) { return f.sharing, nil }

func TestHeldGPUsDBFree(t *testing.T) {
	reader := fakeHeldGPUsReader{
		awake: map[uint]map[int]bool{1: {0: true}},
		sleepers: []store.Instance{
			{UUID: "s1", DeploymentID: 5, NodeID: 1, GPUIndexes: "[1]", State: proto.InstRunning, SleepLevel: 1},
		},
		sharing: []store.Deployment{
			{ID: 5, Sleepable: true, YieldPolicy: yieldpolicy.Idle},
		},
	}

	// A "never" launch cannot take the idle-sharing sleeper's card.
	heldNever, err := HeldGPUs(reader, yieldpolicy.Never)
	if err != nil {
		t.Fatalf("HeldGPUs(never): %v", err)
	}
	if !heldNever[1][0] || !heldNever[1][1] {
		t.Fatalf("heldNever = %+v, want GPU 0 and 1 held", heldNever)
	}

	// An "idle" launch shares cards with the sleeper, so only awake GPU 0 is held.
	heldIdle, err := HeldGPUs(reader, yieldpolicy.Idle)
	if err != nil {
		t.Fatalf("HeldGPUs(idle): %v", err)
	}
	if !heldIdle[1][0] || heldIdle[1][1] {
		t.Fatalf("heldIdle = %+v, want only GPU 0 held", heldIdle)
	}
}

func TestResolveSleepLevelAndAdmitWakeDBFree(t *testing.T) {
	const gib = int64(1 << 30)
	node := &store.Node{
		ID: 1, UUID: "node-1", Name: "host-a",
		GPUs: []store.GPU{{Index: 0, MemoryTotal: 24 * gib}},
	}
	dep := &store.Deployment{ID: 10, Name: "dep-a", ModelID: 1, Sleepable: true}
	awake := store.Instance{UUID: "i1", DeploymentID: 10, NodeID: 1, State: proto.InstRunning, GPUIndexes: "[0]"}

	reader := fakeLedgerReader{
		models: map[uint]*store.Model{1: {ID: 1, WeightBytes: 20 * gib}},
		nodes:  map[uint]*store.Node{1: node},
		deps:   map[uint]*store.Deployment{10: dep},
	}
	lowHost := func(string) (int64, int64, bool) { return 8 * gib, 32 * gib, true }

	// Explicit L1 is refused when host memory cannot hold 20GiB weights.
	level, refusal := ResolveSleepLevel(reader, dep, []store.Instance{awake}, yieldpolicy.LevelL1, lowHost)
	if level != 0 || refusal == nil || refusal.Code != sleep.CodeHostMemoryInsufficient {
		t.Fatalf("L1 resolve = (%d, %+v), want host memory refusal", level, refusal)
	}
	// Auto preference falls back to L2.
	level, refusal = ResolveSleepLevel(reader, dep, []store.Instance{awake}, yieldpolicy.LevelAuto, lowHost)
	if level != proto.SleepLevelL2 || refusal != nil {
		t.Fatalf("auto resolve = (%d, %+v), want L2", level, refusal)
	}

	// AdmitWake admits a sleeper when its card has room, and refuses when an awake occupant holds the card.
	sleepSpec, _ := json.Marshal(proto.InstanceDesiredState{Engine: "vllm", DesiredSleep: 1})
	sleeper := store.Instance{
		UUID: "i-sleep", DeploymentID: 10, NodeID: 1, State: proto.InstRunning,
		GPUIndexes: "[0]", SleepLevel: 1, SleepResidueBytes: 1 * gib, DesiredStateJSON: string(sleepSpec),
	}
	reader.nodeInsts = map[uint][]store.Instance{1: {sleeper}}
	reader.depInsts = map[uint][]store.Instance{10: {sleeper}}
	admitted, refused, err := AdmitWake(reader, [][]store.Instance{{sleeper}}, false)
	if err != nil || len(refused) != 0 || len(admitted) != 1 {
		t.Fatalf("AdmitWake free card: admitted=%d refused=%+v err=%v", len(admitted), refused, err)
	}

	occupant := store.Instance{UUID: "i-occ", DeploymentID: 20, NodeID: 1, State: proto.InstRunning, GPUIndexes: "[0]"}
	reader.deps[20] = &store.Deployment{ID: 20, Name: "other"}
	reader.nodeInsts[1] = []store.Instance{sleeper, occupant}
	admitted, refused, err = AdmitWake(reader, [][]store.Instance{{sleeper}}, false)
	if err != nil || len(admitted) != 0 || len(refused) != 1 {
		t.Fatalf("AdmitWake busy card: admitted=%d refused=%+v err=%v", len(admitted), refused, err)
	}
}

type fakeCachePlanReader struct {
	entries []modelcache.Entry
	policy  store.StoragePolicy
}

func (f fakeCachePlanReader) NodeCacheEntries(uint, uint) ([]modelcache.Entry, error) {
	return f.entries, nil
}

func (f fakeCachePlanReader) StoragePolicy() store.StoragePolicy { return f.policy }

func TestCachePlanDBFree(t *testing.T) {
	const gib = int64(1 << 30)
	usageJSON, _ := json.Marshal([]proto.PathUsage{{
		Kind: "storage_cache", StorageID: 3, Path: "/cache", TotalBytes: 100 * gib, AvailableBytes: 15 * gib,
	}})
	node := &store.Node{ID: 1, UUID: "n1", PathUsage: string(usageJSON)}
	storage := &store.Storage{ID: 3, Name: "nfs-cache", Type: proto.StorageNFSCache}
	eff := store.EffectiveStorage{CacheMaxBytes: 50 * gib}

	used := time.Now().Add(-time.Hour)
	reader := fakeCachePlanReader{
		policy: store.StoragePolicy{ReserveFreeBytes: 5 * gib},
		entries: []modelcache.Entry{
			{ID: 42, SizeBytes: 20 * gib, LastUsed: &used, Backed: true},
		},
	}
	res, err := CachePlan(reader, storage, eff, node, 25*gib)
	if err != nil {
		t.Fatalf("CachePlan: %v", err)
	}
	if res.Refusal != "" || len(res.Evict) != 1 || res.Evict[0] != 42 {
		t.Fatalf("CachePlan result = %+v, want evict entry 42", res)
	}
}
