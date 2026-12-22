package deployment

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ CandidateReader      = (*store.TenantStore)(nil)
	_ CandidateStore       = (*store.Store)(nil)
	_ UnitSuggestionReader = (*store.TenantStore)(nil)
	_ UnitSuggestionStore  = (*store.Store)(nil)
	_ UnitNetworks         = (*network.Service)(nil)
	_ RankTrials           = LaunchTrials{}
)

// clusterFake is deployment 7 of model 11 and the cluster it is placed on:
// what choosing its nodes reads, and the trial plan of a rank. It answers
// what it does not hold as the store does. calls is every step in order; a
// step whose first word is in errs fails with that error.
type clusterFake struct {
	dep       store.Deployment
	nodes     []store.Node
	reqs      nodelabel.Requirements
	insts     []store.Instance
	awake     map[uint]map[int]bool
	sharing   []store.Deployment
	images    map[string]store.Image
	offline   map[string]bool              // by the hub, not by the stored state
	networkOf map[uint]uint                // node to compute network
	refusals  map[string]*scheduler.Reason // of a trial, by node UUID
	errs      map[string]error
	calls     []string
}

// newClusterFake is a cluster of n online NVIDIA nodes with one free card
// each, all on compute network 1.
func newClusterFake(n int) *clusterFake {
	f := &clusterFake{
		dep: store.Deployment{ID: 7, TenantID: 3, Name: "chat", ModelID: 11, Engine: "vllm", Image: "example/vllm:test", Replicas: 1,
			Placement: `{"tp":1}`, PlacementStrategy: store.PlacementSpread, State: store.DeployActive},
		offline: map[string]bool{}, networkOf: map[uint]uint{}, refusals: map[string]*scheduler.Reason{}, errs: map[string]error{},
	}
	for i := 1; i <= n; i++ {
		f.nodes = append(f.nodes, store.Node{ID: uint(i), UUID: fmt.Sprintf("n-%d", i), Name: fmt.Sprintf("name-%d", i), State: store.NodeStateOnline,
			Arch: "amd64", GPUVendor: "nvidia", GPUs: []store.GPU{{Index: 0, Name: "GPU", Vendor: "nvidia", ComputeCapability: "8.0", MemoryTotal: 80 << 30}}})
		f.networkOf[uint(i)] = 1
	}
	return f
}

func (f *clusterFake) step(name string) error {
	f.calls = append(f.calls, name)
	word, _, _ := strings.Cut(name, " ")
	return f.errs[word]
}

func (f *clusterFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
}

func (f *clusterFake) online(uuid string) bool { return !f.offline[uuid] }

func (f *clusterFake) Deployment(id uint) (*store.Deployment, error) {
	if err := f.step("read"); err != nil {
		return nil, err
	}
	if id != f.dep.ID {
		return nil, store.ErrNotFound
	}
	dep := f.dep
	return &dep, nil
}

func (f *clusterFake) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	if err := f.step("instances"); err != nil {
		return nil, err
	}
	if depID != f.dep.ID {
		return nil, nil
	}
	return slices.Clone(f.insts), nil
}

func (f *clusterFake) DeploymentRequirements(id uint) (nodelabel.Requirements, error) {
	if err := f.step("requirements"); err != nil {
		return nil, err
	}
	if id != f.dep.ID {
		return nil, nil
	}
	return f.reqs, nil
}

func (f *clusterFake) listNodes() ([]store.Node, error) {
	if err := f.step("nodes"); err != nil {
		return nil, err
	}
	return slices.Clone(f.nodes), nil
}

func (f *clusterFake) FleetNodes() ([]store.Node, error) { return f.listNodes() }
func (f *clusterFake) ListNodes() ([]store.Node, error)  { return f.listNodes() }

func (f *clusterFake) AwakeGPUHolders() (map[uint]map[int]bool, error) {
	if err := f.step("awake"); err != nil {
		return nil, err
	}
	held := map[uint]map[int]bool{}
	for node, cards := range f.awake {
		held[node] = cards
	}
	return held, nil
}

func (f *clusterFake) SharingDeployments() ([]store.Deployment, error) {
	if err := f.step("sharing"); err != nil {
		return nil, err
	}
	return f.sharing, nil
}

func (f *clusterFake) SleepingGPUHolders() ([]store.Instance, error) {
	return nil, f.step("sleepers")
}

func (f *clusterFake) ModelFilesForModel(modelID uint) ([]store.ModelFile, error) {
	return nil, f.step(fmt.Sprintf("files %d", modelID))
}

func (f *clusterFake) GetModel(id uint) (*store.Model, error) {
	if err := f.step(fmt.Sprintf("model %d", id)); err != nil {
		return nil, err
	}
	if id != f.dep.ModelID {
		return nil, store.ErrNotFound
	}
	return &store.Model{ID: id, Source: "huggingface", SourceID: "org/chat", Revision: "main", Name: "chat"}, nil
}

func (f *clusterFake) ImageByRef(ref string) (*store.Image, error) {
	if err := f.step("image " + ref); err != nil {
		return nil, err
	}
	image, ok := f.images[ref]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &image, nil
}

func (f *clusterFake) GetImageSeries(id uint) (*store.ImageSeries, error) {
	if err := f.step(fmt.Sprintf("series %d", id)); err != nil {
		return nil, err
	}
	return nil, store.ErrNotFound
}

func (f *clusterFake) NodeProviders([]uint) (map[uint]store.NodeProvider, error) {
	return nil, f.step("providers")
}

func (f *clusterFake) KubeClusterRefs([]uint) (map[uint]store.KubeCluster, error) {
	return nil, f.step("kube")
}

func (f *clusterFake) SlurmClusterRefs([]uint) (map[uint]store.SlurmCluster, error) {
	return nil, f.step("slurm")
}

func (f *clusterFake) StorageScopes([]*store.Node) (map[uint][]store.Storage, error) {
	return nil, f.step("storages")
}

func (f *clusterFake) resolvedOn(node store.Node) (netplan.Resolved, bool) {
	id, ok := f.networkOf[node.ID]
	return netplan.Resolved{NodeID: node.ID, Role: netplan.RoleCompute, Network: netplan.Network{ID: id, Name: fmt.Sprintf("net-%d", id)},
		IP: fmt.Sprintf("10.0.0.%d", node.ID), Source: netplan.SourceNode}, ok
}

func (f *clusterFake) Resolve(nodes []store.Node) (netplan.Resolution, error) {
	if err := f.step("resolve"); err != nil {
		return nil, err
	}
	out := netplan.Resolution{}
	for _, node := range nodes {
		if resolved, ok := f.resolvedOn(node); ok {
			out = append(out, resolved)
		}
	}
	return out, nil
}

func (f *clusterFake) ComputeGroup(nodes []store.Node) (netplan.Group, error) {
	names := make([]string, len(nodes))
	group := netplan.Group{Ranks: map[uint]netplan.Resolved{}}
	for i, node := range nodes {
		names[i] = node.UUID
		group.Ranks[node.ID], _ = f.resolvedOn(node)
	}
	if err := f.step("group " + strings.Join(names, " ")); err != nil {
		return netplan.Group{}, err
	}
	return group, nil
}

// TrialRank names what it was asked to plan; a context other than the
// request's, or another deployment's or model's rank, says so.
func (f *clusterFake) TrialRank(ctx context.Context, dep *store.Deployment, _ nodelabel.Requirements, node *store.Node, model *store.Model, topology planning.DistTopology) (*scheduler.Reason, error) {
	name := fmt.Sprintf("trial %s rank %d of %d at %s", node.UUID, topology.NodeRank, topology.NNodes, topology.NodeAddress)
	if ctx.Value(lifecycleRequestKey{}) == nil || dep.ID != f.dep.ID || model.ID != f.dep.ModelID {
		name += " of something else"
	}
	if err := f.step(name); err != nil {
		return nil, err
	}
	return f.refusals[node.UUID], nil
}
