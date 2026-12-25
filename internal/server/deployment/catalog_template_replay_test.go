package deployment

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func mustCreateRow(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertTemplateReason(t *testing.T, err error, reason string) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Params()["reason"] != reason {
		t.Fatalf("error %v, want %s", err, reason)
	}
}

func TestTemplateReplayCanonicalizesLegacyPDMode(t *testing.T) {
	selection := deploy.CatalogSelection{PDMode: "vllm-nixl", WeightProvider: "huggingface", WeightRepoID: "org/model", Quantization: "bf16"}
	spec, err := templateSpecFromSnapshot(selection, "runner:old")
	if err != nil || spec.PDMode != "vllm-nixl-ucx" {
		t.Fatalf("replayed PD mode %q, err %v", spec.PDMode, err)
	}
}

func TestTemplateSnapshotKeepsImageAliasesOnlyForTheSameImage(t *testing.T) {
	selection := deploy.CatalogSelection{Image: "runner:old", ImageSources: []string{"mirror:old"}, WeightProvider: "huggingface", WeightRepoID: "org/model", Quantization: "bf16"}
	for _, image := range []string{"runner:old", "runner:new"} {
		spec, err := templateSpecFromSnapshot(selection, image)
		if err != nil {
			t.Fatal(err)
		}
		if (len(spec.ImageSources) > 0) != (image == "runner:old") {
			t.Fatalf("image %s sources %v", image, spec.ImageSources)
		}
	}
}

func TestTemplateLayoutRecoversParallelismFromOlderLaunches(t *testing.T) {
	dep := &store.Deployment{Engine: "vllm", NNodes: 2}
	launch := proto.InstanceDesiredState{ResolvedLaunch: proto.ResolvedLaunch{Argv: []string{"--tensor-parallel-size", "4", "--pipeline-parallel-size", "2"}}}
	raw, err := json.Marshal(launch)
	mustCreateRow(t, err)
	ranks := []templateRank{{instance: store.Instance{DesiredStateJSON: string(raw)}}}
	var in templateexport.Input
	mustCreateRow(t, templateLayout(dep, planning.Placement{}, ranks, &in))
	if in.MultiNode == nil || *in.MultiNode != (parallelism.MultiNodeShape{TP: 4, PP: 2, Nodes: 2, Replicas: 1}) {
		t.Fatalf("recovered %+v", in.MultiNode)
	}
	ranks[0].instance.DesiredStateJSON = "{}"
	assertTemplateReason(t, templateLayout(dep, planning.Placement{}, ranks, &in), templateexport.ReasonLaunchMissing)
	ranks[0].instance.DesiredStateJSON = "{"
	if err := templateLayout(dep, planning.Placement{}, ranks, &in); err == nil {
		t.Fatal("corrupt launch accepted")
	}
	ranks[0].instance.DesiredStateJSON = string(raw)
	dep.ExtraArgs = "--seed '"
	if err := templateLayout(dep, planning.Placement{}, ranks, &in); err == nil || !strings.Contains(err.Error(), "extra_args") {
		t.Fatalf("corrupt parallel settings: %v", err)
	}
}

func TestTemplateLayoutCannotFlattenAsymmetricPDUnits(t *testing.T) {
	pd := &planning.PDPlacement{Mode: "vllm-nixl", Roles: map[string]planning.PDRole{
		pdmode.RolePrefill: {TP: 2, Units: []planning.PDUnit{{NodeUUID: "first"}, {NodeUUID: "second", Followers: []planning.PDRank{{NodeUUID: "third"}}}}},
	}}
	err := templateLayout(&store.Deployment{}, planning.Placement{PD: pd}, nil, &templateexport.Input{})
	assertTemplateReason(t, err, templateexport.ReasonRoleShape)
}

func TestTemplateRankReplaysOnlyItsOwnNetworkAndGeneration(t *testing.T) {
	record := planning.ScheduleRecord{Network: &planning.ScheduleNetwork{Compute: &planning.ComputeNetworkRecord{IP: "192.0.2.1", Name: "rdma", HCAs: []string{"mlx5_1"}}}}
	rank := templateRank{unit: planning.Unit{Ranks: make([]planning.UnitRank, 2)},
		instance: store.Instance{NNodes: 2, DistGroup: "current", DistAttempt: 1, ScheduleExpl: record.Encode()},
		leader:   store.Instance{ScheduleExpl: record.Encode()}}
	desired := &proto.InstanceDesiredState{NNodes: 2, DistGroup: "current", DistAttempt: 1}
	request := planning.LaunchRequest{Node: &store.Node{UUID: "a"}}
	mustCreateRow(t, rank.apply(&request, desired))
	if request.MasterAddr != "192.0.2.1" {
		t.Fatalf("missing leader address %q", request.MasterAddr)
	}
	desired.Peers = &proto.PeersFile{NNodes: 2, MasterAddr: "192.0.2.3", Ranks: []proto.PeerRank{
		{NodeUUID: "a", HCAs: []proto.PeerHCA{{Name: "mlx5_0"}}}, {NodeUUID: "b"},
	}}
	mustCreateRow(t, rank.apply(&request, desired))
	if !slices.Equal(request.Topology.Network.HCAs, []string{"mlx5_1"}) || request.MasterAddr != desired.Peers.MasterAddr {
		t.Fatal("lost launch network or rendezvous")
	}
	record.Network.Compute.HCAs = nil
	rank.instance.ScheduleExpl = record.Encode()
	mustCreateRow(t, rank.apply(&request, desired))
	if !slices.Equal(request.Topology.Network.HCAs, []string{"mlx5_0"}) {
		t.Fatal("older schedule lost its peer rails")
	}
	desired.Peers.Ranks[0].NodeUUID = "stale"
	assertTemplateReason(t, rank.apply(&request, desired), templateexport.ReasonLaunchChanged)
	desired.Peers = nil
	desired.DistAttempt++
	assertTemplateReason(t, rank.apply(&request, desired), templateexport.ReasonLaunchChanged)
	desired.DistAttempt--
	request.Placement.PD = &planning.PDPlacement{Mode: "vllm-nixl"}
	assertTemplateReason(t, rank.apply(&request, desired), templateexport.ReasonPD)
}

func TestTemplateReplayChecksFilePathsAndChecksums(t *testing.T) {
	asset := proto.RuntimeAsset{SHA256: "hash", File: "assets/entry.py", UnpackTo: "/opt/entry.py"}
	actual := proto.ResolvedLaunch{RuntimeAssets: []proto.RuntimeAsset{asset}}
	for _, field := range []string{"file", "target", "digest"} {
		other := asset
		switch field {
		case "file":
			other.File = "assets/other.py"
		case "target":
			other.UnpackTo = "/opt/other.py"
		case "digest":
			other.SHA256 = "new"
		}
		if sameExecutable(actual, proto.ResolvedLaunch{RuntimeAssets: []proto.RuntimeAsset{other}}) {
			t.Fatalf("ignored changed %s", field)
		}
	}
}

func TestTemplateModelUsesOnlyThePrimaryWeightsBoundToEachRank(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "template_primary_weights"), bus.New())
	mustCreateRow(t, err)
	t.Cleanup(func() { _ = st.Close() })
	model := store.Model{ID: 1, Revision: "main"}
	inst := store.Instance{ID: 1}
	file := store.ModelFile{ModelID: model.ID, Revision: "pinned", SizeBytes: 2969854224}
	mustCreateRow(t, st.DB().Create(&file).Error)
	mustCreateRow(t, st.DB().Create(&store.InstanceModelFile{InstanceID: inst.ID, ModelID: model.ID, ModelFileID: file.ID}).Error)
	// An auxiliary model mounted on the same rank has no bearing on the
	// primary weights. Its file may already have been removed.
	other := store.InstanceModelFile{InstanceID: inst.ID, ModelID: model.ID + 1, ModelFileID: 99999}
	mustCreateRow(t, st.DB().Create(&other).Error)
	var in templateexport.Input
	ranks := []templateRank{{instance: inst}, {instance: store.Instance{ID: inst.ID + 99}}}
	mustCreateRow(t, loadTemplateModel(st, &model, ranks, &in))
	if in.Model.WeightBytes != 2969854224 || !slices.Equal(in.Model.ResolvedRevisions, []string{file.Revision, model.Revision}) {
		t.Fatalf("mixed bound and unbound ranks: %+v", in.Model)
	}
	mustCreateRow(t, st.DB().Model(&other).Update("model_id", model.ID).Error)
	if err := loadTemplateModel(st, &model, ranks, &in); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing primary file: %v", err)
	}
}

func TestTemplateLaunchRejectsAStaleRankOrDifferentCardCount(t *testing.T) {
	dep := &store.Deployment{ID: 1, Engine: "vllm", Image: "runner:vllm", NNodes: 2, Placement: `{"tp":2,"pp":1}`}
	rank := templateRank{instance: store.Instance{UUID: "leader", NNodes: 2}, unit: planning.Unit{Ranks: make([]planning.UnitRank, 2)}}
	desired := proto.InstanceDesiredState{
		UUID: rank.instance.UUID, DeploymentID: dep.ID, Image: dep.Image, NNodes: 1,
		ResolvedLaunch: proto.ResolvedLaunch{Argv: []string{"--tensor-parallel-size", "2"}},
	}
	replay := templateReplay{dep: dep, image: dep.Image, model: &store.Model{}}
	allocation := templateAllocation{node: &store.Node{}, indexes: []int{0}}
	check := func() {
		t.Helper()
		assertTemplateReason(t, replay.verify(rank, allocation, &desired), templateexport.ReasonLaunchChanged)
	}
	check()
	desired.NNodes = 2
	replay.multiNode = &parallelism.MultiNodeShape{Nodes: 2, TP: 4, PP: 1}
	check()
	replay.multiNode.TP = 2
	allocation.indexes = []int{0, 1}
	check()
}

func TestServingLaunchKeepsOnlyExecutedSettings(t *testing.T) {
	in := templateexport.Input{
		TemplateEnv: map[string]string{"UNUSED": "spec"},
		UserEnv:     map[string]string{"UNUSED": "user", "PORT": "${API_PORT}"},
		TemplateSpec: &inferencecatalog.InferenceSpec{API: &inferenceapi.Contract{
			Metrics:    &inferenceapi.Metrics{Port: inferenceapi.MetricsPortSeparate},
			Operations: []inferenceapi.Operation{{Type: inferenceapi.OperationEmbeddings}},
		}},
	}
	launch := proto.ResolvedLaunch{
		Env:         map[string]string{"PORT": "31001"},
		APIContract: json.RawMessage(`{"operations":[{"type":"openai.chat"}]}`),
	}
	if err := captureServingLaunch(&in, launch, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(in.TemplateEnv) != 0 || len(in.UserEnv) != 1 || in.UserEnv["PORT"] != "${API_PORT}" {
		t.Fatalf("unexpected exported environment %+v %+v", in.TemplateEnv, in.UserEnv)
	}
	api := in.TemplateSpec.API
	if api == nil || api.Metrics == nil || api.Metrics.Port != inferenceapi.MetricsPortSeparate || len(api.Operations) != 1 || api.Operations[0].Type != inferenceapi.OperationChat {
		t.Fatalf("lost metrics or serving operation: %+v", api)
	}
	var empty templateexport.Input
	if err := captureServingLaunch(&empty, proto.ResolvedLaunch{}, nil, &store.Model{}, nil); err != nil || len(empty.Model.Operations) != 0 {
		t.Fatalf("inferred an undeclared API: %+v, %v", empty.Model.Operations, err)
	}
}

func TestTemplateReplayUsesTheLaunchImagesKVDeclaration(t *testing.T) {
	dep := &store.Deployment{ID: 1, Engine: "vllm", Image: "registry.example/fixture:memory", NNodes: 1,
		Placement: `{"tp":1}`, QuickParams: `{"kv_offloading_size":8}`}
	rank := templateRank{instance: store.Instance{UUID: "leader", NNodes: 1}}
	allocation := templateAllocation{node: &store.Node{GPUs: []store.GPU{{Index: 0, Vendor: "ascend", MemoryTotal: 64 << 30}}}, indexes: []int{0}}
	model := &store.Model{Name: "fixture", WeightBytes: 1 << 30}
	req, _, _, err := planning.DeploymentLaunch(dep, nil, allocation.node, model, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Topology.NNodes = 1
	req.ImageKV = deploy.ImageKVOffload{Image: dep.Image, Engine: dep.Engine, Vendor: "ascend", MemoryTier: "supported"}
	plan, err := planning.ResolveAllocatedLaunch(req, allocation.indexes, 1, req.Placement.Parallelism(1), 30000, nil, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	desired := proto.InstanceDesiredState{UUID: rank.instance.UUID, DeploymentID: dep.ID, Image: dep.Image, APIPort: 30000, ResolvedLaunch: plan.Resolved}
	replay := templateReplay{dep: dep, image: dep.Image, model: model, imageKV: req.ImageKV}
	if err := replay.verify(rank, allocation, &desired); err != nil {
		t.Fatal(err)
	}
	replay.imageKV = deploy.ImageKVOffload{}
	assertTemplateReason(t, replay.verify(rank, allocation, &desired), templateexport.ReasonLaunchChanged)
}
