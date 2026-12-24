package seed

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ppuDeviceName is a device that satisfies the GPU predicate these profiles
// carry, so a vector is defined by its card count and vendor rather than by a
// name the predicate would have rejected first.
const ppuDeviceName = "PPU-M890"

func TestQwen4M890PFP8LaunchUsesAssignedCards(t *testing.T) {
	for engineName, tpFlag := range map[string]string{"sglang": "--tp-size", "vllm": "--tensor-parallel-size"} {
		t.Run(engineName, func(t *testing.T) {
			model, spec := catalogSpec(t, "qwen/qwen4-35b-a3b", "fp8-"+engineName+"-ppu-m890p")
			if engineName == "vllm" {
				// vLLM also supplies these defaults, so check the exported profile itself.
				checkM890PLoopback(t, spec.Env)
			}
			pred := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, Name: spec.GPUs.Name, CC: spec.GPUs.CC}
			for name, want := range map[string]bool{"PPU M890P": true, "PPU M890": false, "M890PX": false} {
				if chipmatch.Evaluate(chipmatch.GPU{Vendor: "ppu", Name: name}, pred).Matched != want {
					t.Errorf("incorrect match for %s", name)
				}
			}
			st, err := store.Open(filepath.Join(t.TempDir(), "m890p.db"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			meta, err := json.Marshal(model.ModelConfig)
			if err != nil {
				t.Fatal(err)
			}
			paths, err := json.Marshal([]proto.PathUsage{{Kind: "models", AvailableBytes: 2 << 40}})
			if err != nil {
				t.Fatal(err)
			}
			for _, gib := range []int64{128, 144} {
				gpu := store.GPU{Index: 0, Name: "PPU M890P", Vendor: "ppu", MemoryTotal: gib << 30}
				node := &store.Node{UUID: "m890p", GPUVendor: "ppu", PathUsage: string(paths)}
				for i := range 4 {
					gpu.Index = i
					node.GPUs = append(node.GPUs, gpu)
				}
				materialized, err := deploy.Materialize(deploy.MaterializeInput{Engine: spec.Engine, TemplateArgs: spec.Args, Cards: []deploy.CardFacts{{Name: gpu.Name, MemoryTotalBytes: gpu.MemoryTotal}}})
				if err != nil {
					t.Fatal(err)
				}
				out := (planning.Input{Model: &store.Model{Name: model.ModelID, Meta: string(meta), WeightBytes: spec.WeightBytes}, Node: node, Engine: spec.Engine, Quick: materialized.Quick, RuntimeWeightBytes: spec.RuntimeWeightBytes, PlacementResolver: spec.Placement.Resolver}).Evaluate(st)
				if !out.Result.OK || out.Result.Plan == nil || len(out.Result.Plan.GPUIndexes) != 1 || out.PlacementError != nil || out.Placement.Variables["TP_SIZE"] != int64(1) {
					t.Fatalf("%d GiB: result=%+v placement=%+v err=%v", gib, out.Result, out.Placement, out.PlacementError)
				}
			}
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				cards, nodes int
				memoryGiB    float64
				accept       bool
			}{
				{1, 1, 144, true}, {2, 1, 144, true}, {4, 1, 144, false}, {1, 1, 127, false},
				{3, 1, 144, false}, {8, 1, 144, false}, {2, 2, 144, false}, {2, 1, 96, false},
			} {
				result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, placement.GPU{
					Count: tc.cards, NNodes: tc.nodes, MinMemoryGiB: tc.memoryGiB, Vendor: "ppu",
				})
				if err != nil || (result.Reason == "") != tc.accept {
					t.Fatalf("placement %+v: reason=%q err=%v", tc, result.Reason, err)
				}
				if !tc.accept {
					continue
				}
				if result.Prefer != 0 || result.Variables["TP_SIZE"] != int64(tc.cards) {
					t.Fatalf("%d cards: unexpected placement %+v", tc.cards, result)
				}
				materialized, err := deploy.Materialize(deploy.MaterializeInput{Engine: spec.Engine, TemplateArgs: spec.Args})
				if err != nil {
					t.Fatal(err)
				}
				launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
					Engine: engine, Entrypoint: spec.Entrypoint, APIContract: spec.API,
					PlacementVariables: result.Variables,
					TemplateDockerArgs: spec.DockerArgs, TemplateMemlockUnlimited: spec.MemlockUnlimited,
					Params: deploy.Params{
						ModelPath: "/model", APIPort: 30000, AssignedGPUs: tc.cards, TensorParallel: tc.cards,
						Quick: materialized.Quick, TemplateArgs: materialized.TemplateResidual, TemplateEnv: spec.Env,
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				command := append(slices.Clone(launch.Entrypoint), launch.Argv...)
				if engineName == "sglang" && (len(launch.Entrypoint) < 3 || !slices.Equal(launch.Entrypoint[:3], []string{"python", "-m", "sglang.launch_server"}) || len(launch.Argv) != 0) {
					t.Fatalf("SGLang must run its module directly: %v", launch)
				}
				if engineName == "vllm" && (!slices.Equal(launch.Entrypoint, spec.Entrypoint) || len(launch.Argv) == 0) {
					t.Fatalf("vLLM must keep the PPU wrapper and arguments: %v", launch)
				}
				if engineName == "vllm" {
					checkM890PLoopback(t, launch.Env)
				}
				if commandFlagCount(command, "--reasoning-parser") != 1 || commandFlagCount(command, "--tool-call-parser") != 1 {
					t.Fatalf("unexpected entrypoint or parser options: %v", command)
				}
				if slices.Contains(launch.DockerArgs, "--ipc=host") || slices.Contains(launch.DockerArgs, "--init") || (engineName == "vllm" && !slices.Contains(launch.DockerArgs, "memlock=-1:-1")) {
					t.Fatalf("unexpected runtime arguments: %v", launch.DockerArgs)
				}
				if commandFlagCount(command, tpFlag) != 1 || commandFlagValue(command, tpFlag) != strconv.Itoa(tc.cards) {
					t.Fatalf("%d cards: want one %s %d in %v", tc.cards, tpFlag, tc.cards, command)
				}
			}
		})
	}
}

func checkM890PLoopback(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{"NCCL_SOCKET_IFNAME", "GLOO_SOCKET_IFNAME"} {
		if env[key] != "lo" {
			t.Errorf("%s = %q, want lo", key, env[key])
		}
	}
}

func TestQwenImage21M890PImportAndLaunch(t *testing.T) {
	data, err := os.ReadFile("../../../../build/inference-templates/qwen-image21-m890p/model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := inferencecatalog.ParseYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 1 || catalog.Models[0].ModelID != "qwen/qwen-image-2.1" || len(catalog.Models[0].Specs) != 1 {
		t.Fatal("expected only the M890P profile for Qwen-Image-2.1")
	}
	checkQwenImageProfileMerge(t, catalog)
	spec := catalog.Models[0].Specs[0]
	if spec.Name != "bf16-sglang-ppu-m890p-single-gpu" || spec.Engine != "sglang" {
		t.Fatalf("unexpected profile %s/%s", spec.Name, spec.Engine)
	}
	pred := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, Name: spec.GPUs.Name}
	for name, want := range map[string]bool{"ZW-M890P": true, "PPU M890P": true, "M890": false, "ZW810E": false} {
		if chipmatch.Evaluate(chipmatch.GPU{Vendor: "ppu", Name: name}, pred).Matched != want {
			t.Errorf("incorrect match for %s", name)
		}
	}
	for _, tc := range []struct {
		cards, nodes int
		accept       bool
	}{{1, 1, true}, {2, 1, false}, {1, 2, false}} {
		result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, placement.GPU{
			Count: tc.cards, NNodes: tc.nodes, Vendor: "ppu", MinMemoryGiB: 126.7,
		})
		if err != nil || (result.Reason == "") != tc.accept {
			t.Fatalf("placement %+v: %s, %v", tc, result.Reason, err)
		}
	}
	if spec.API == nil || len(spec.API.Operations) != 1 {
		t.Fatal("missing image generation API")
	}
	op := spec.API.Operations[0]
	if op.Type != "openai.image.generate" || op.Endpoint != "/v1/images/generations" ||
		op.RequestDefaults["output_format"] != "png" || op.RequestDefaults["response_format"] != "b64_json" {
		t.Fatalf("unexpected image generation contract: %+v", op)
	}
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	version := deploy.ImageEngineVersion(spec.Engine, spec.Image, "")
	if version != "0.5.18" {
		t.Fatalf("ASLLM image selected SGLang %q", version)
	}
	effective, err := deploy.ResolveEffectiveCommand(deploy.ContainerOverrides{}, spec.Entrypoint)
	if err != nil {
		t.Fatal(err)
	}
	materialized, err := deploy.Materialize(deploy.MaterializeInput{
		Engine: spec.Engine, TemplateArgs: spec.Args, EngineVersion: version, Command: &effective,
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
		Engine: engine, Entrypoint: spec.Entrypoint, APIContract: spec.API,
		Params: deploy.Params{ModelPath: "/model", APIPort: 31007, AssignedGPUs: 1,
			Quick: materialized.Quick, TemplateArgs: materialized.TemplateResidual, TemplateEnv: spec.Env},
	})
	if err != nil {
		t.Fatal(err)
	}
	checkM890PLoopback(t, launch.Env)
	command := append(slices.Clone(launch.Entrypoint), launch.Argv...)
	if slices.Contains(command, "--enable-metrics") {
		t.Fatal("the 0.5.18 diffusion server does not accept --enable-metrics")
	}
	if len(command) < 2 || command[0] != "sglang" || command[1] != "serve" {
		t.Fatalf("unexpected diffusion entrypoint: %v", command)
	}
	for flag, value := range map[string]string{
		"--model-type": "diffusion", "--num-gpus": "1",
		"--model-path": "/model", "--port": "31007",
	} {
		if commandFlagCount(command, flag) != 1 || commandFlagValue(command, flag) != value {
			t.Errorf("want exactly one %s %s in %v", flag, value, command)
		}
	}
}

func checkQwenImageProfileMerge(t *testing.T, imported inferencecatalog.FlatCatalog) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "qwen-image.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	upstream, _ := catalogSpec(t, "qwen/qwen-image-2.1", "bf16-sglang-nvidia-single-gpu")
	models, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{upstream}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReconcileInferenceCatalog(models); err != nil {
		t.Fatal(err)
	}
	rows, err := inferencecatalog.ToFlatStoreModels(imported)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ImportUserInferenceCatalog(rows, false); err != nil {
		t.Fatal(err)
	}
	got, err := st.InferenceModelByModelID(upstream.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, spec := range got.Specs {
		sources[spec.Name] = spec.Source
	}
	if sources["bf16-sglang-nvidia-single-gpu"] != "upstream" ||
		sources["bf16-sglang-diffusers-ppu-zw810e"] != "upstream" ||
		sources["bf16-sglang-ppu-m890p-single-gpu"] != "user" {
		t.Fatalf("import must add the M890P profile without replacing upstream profiles: %v", sources)
	}
}

func TestQwenImage21ZW810EPlacement(t *testing.T) {
	_, spec := catalogSpec(t, "qwen/qwen-image-2.1", "bf16-sglang-diffusers-ppu-zw810e")
	for _, tc := range []struct {
		nodes, cards int
		accept       bool
	}{
		{1, 1, true}, {1, 2, true}, {1, 4, true},
		{1, 3, false}, {1, 8, false}, {2, 1, false}, {2, 4, false},
	} {
		result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, placement.GPU{
			Count: tc.cards, NNodes: tc.nodes, Vendor: "ppu",
		})
		if err != nil {
			t.Fatal(err)
		}
		if (result.Reason == "") != tc.accept || (tc.accept && result.Variables["GPU_COUNT"] != int64(tc.cards)) {
			t.Errorf("%d nodes × %d cards: reason=%q variables=%v", tc.nodes, tc.cards, result.Reason, result.Variables)
		}
	}
}

// ppuPinnedCardCount matches a resolver that only accepts one exact card count.
var ppuPinnedCardCount = regexp.MustCompile(`gpu\.count != (\d+)`)

type ppuTopologyExpectation struct {
	model   string
	spec    string
	count   int
	reject  []int
	tp      int
	pp      int
	ppInArg bool
}

// ppuFixedTopologyProfiles are the PPU profiles whose passing run pinned a
// multi-GPU topology. Each must keep its exact card count: a resolver that
// grows a wildcard would silently publish a TP4-proved checkpoint as "any
// count", which is the defect these profiles exist to prevent.
var ppuFixedTopologyProfiles = []ppuTopologyExpectation{
	{model: "qwen/qwen3-235b-a22b-instruct-2507", spec: "bf16-vllm-ppu-tp8-ac9c66cc", count: 8, reject: []int{1, 2, 4}, tp: 8, pp: 1},
	{model: "qwen/qwen3.5-397b-a17b", spec: "int4-vllm-ppu-tp4-df333de3", count: 4, reject: []int{1, 2, 8}, tp: 4, pp: 1},
	{model: "poolside/laguna-s-2.1", spec: "int4-vllm-ppu-tp2-a6977d07", count: 2, reject: []int{1, 4, 8}, tp: 2, pp: 1},
	{model: "deepseek-ai/deepseek-v4-flash", spec: "fp8-vllm-ppu-pp4-60d8d707", count: 4, reject: []int{1, 2, 8}, tp: 1, pp: 4, ppInArg: true},
}

func catalogSpec(t *testing.T, modelID, specName string) (inferencecatalog.InferenceModel, inferencecatalog.InferenceSpec) {
	t.Helper()
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range catalog.Models {
		if model.ModelID != modelID {
			continue
		}
		for _, spec := range model.Specs {
			if spec.Name == specName {
				return model, spec
			}
		}
		t.Fatalf("%s is missing spec %s", modelID, specName)
	}
	t.Fatalf("catalog is missing model %s", modelID)
	return inferencecatalog.InferenceModel{}, inferencecatalog.InferenceSpec{}
}

// ppuResolve runs a profile resolver against a concrete PPU vector. The
// per-device memory is deliberately generous so an accepted count fails for a
// topology reason rather than a capacity one.
func ppuResolve(t *testing.T, spec inferencecatalog.InferenceSpec, count int) placement.Result {
	t.Helper()
	names := make([]string, count)
	memories := make([]float64, count)
	for index := range names {
		names[index], memories[index] = ppuDeviceName, 96
	}
	result, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{
		Count: count, Vendor: spec.GPUs.Vendor, Names: names, MemoriesGiB: memories, MinMemoryGiB: 64,
	})
	if err != nil {
		t.Fatalf("%s/%s count=%d: %v", spec.Name, spec.GPUs.Vendor, count, err)
	}
	return result
}

func TestPPUFixedTopologyProfilesAcceptOnlyTheirProvedCardCount(t *testing.T) {
	for _, expected := range ppuFixedTopologyProfiles {
		t.Run(expected.model, func(t *testing.T) {
			_, spec := catalogSpec(t, expected.model, expected.spec)
			accepted := ppuResolve(t, spec, expected.count)
			if accepted.Reason != "" {
				t.Fatalf("%s rejects its proved %d-GPU topology: %s", spec.Name, expected.count, accepted.Reason)
			}
			// The resolver's own variables must agree with the launch flags. A
			// profile that pinned TP_SIZE but left PP_SIZE implicit would expand
			// --pipeline-parallel-size to the default 1 and under-consume the
			// assigned world.
			if got := accepted.Variables["TP_SIZE"]; got != int64(expected.tp) {
				t.Errorf("%s TP_SIZE=%v, want %d", spec.Name, got, expected.tp)
			}
			if got := accepted.Variables["PP_SIZE"]; got != int64(expected.pp) {
				t.Errorf("%s PP_SIZE=%v, want %d", spec.Name, got, expected.pp)
			}
			for _, count := range expected.reject {
				if rejected := ppuResolve(t, spec, count); rejected.Reason == "" {
					t.Errorf("%s accepts %d GPUs; only the proved %d-GPU topology may be published", spec.Name, count, expected.count)
				}
			}
		})
	}
}

func TestPPUFixedTopologyProfilesLaunchTheProvedTopology(t *testing.T) {
	for _, expected := range ppuFixedTopologyProfiles {
		t.Run(expected.model, func(t *testing.T) {
			_, spec := catalogSpec(t, expected.model, expected.spec)
			accepted := ppuResolve(t, spec, expected.count)
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(err)
			}
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine,
				Params: deploy.Params{
					ModelPath: "/model", APIPort: 30000,
					// The scheduler assigns exactly the GPUs the resolver demanded,
					// so the local tensor parallel degree is their count.
					TensorParallel: expected.count, TemplateArgs: spec.Args, TemplateEnv: spec.Env,
				},
				PlacementVariables: accepted.Variables,
				APIContract:        spec.API,
			})
			if err != nil {
				t.Fatal(err)
			}
			command := append(append([]string(nil), launch.Entrypoint...), launch.Argv...)
			// A topology flag may appear exactly once. A second copy would mean the
			// engine injected its own value alongside the profile's, and the engine
			// keeps whichever it parses last - so counting is the assertion, not just
			// reading the first match.
			if got := commandFlagValue(command, "--tensor-parallel-size"); got != strconv.Itoa(expected.tp) {
				t.Errorf("%s launched --tensor-parallel-size %q, want %d: %v", spec.Name, got, expected.tp, command)
			}
			if count := commandFlagCount(command, "--tensor-parallel-size"); count != 1 {
				t.Errorf("%s has %d --tensor-parallel-size flags, want 1: %v", spec.Name, count, command)
			}
			got := commandFlagValue(command, "--pipeline-parallel-size")
			count := commandFlagCount(command, "--pipeline-parallel-size")
			if expected.ppInArg {
				if got != strconv.Itoa(expected.pp) || count != 1 {
					t.Errorf("%s launched --pipeline-parallel-size %q (%d flags), want %d once: %v", spec.Name, got, count, expected.pp, command)
				}
				return
			}
			if count != 0 {
				t.Errorf("%s launched an unexpected --pipeline-parallel-size %q: %v", spec.Name, got, command)
			}
		})
	}
}

// TestPPUPipelineProfileRefusesToLaunchWithoutPipelineParallelism is the negative
// half of the pipeline contract above. The catalog profile is the only layer
// that supplies pipeline parallelism, so a spec edit that drops the
// placeholder, or pinning it to a single stage, is the failure mode that
// would publish a PP4-proved checkpoint as a single-stage launch: the launch
// has to stop rather than quietly consume fewer GPUs than placement assigned.
func TestPPUPipelineProfileRefusesToLaunchWithoutPipelineParallelism(t *testing.T) {
	_, spec := catalogSpec(t, "deepseek-ai/deepseek-v4-flash", "fp8-vllm-ppu-pp4-60d8d707")
	if !containsArgumentPair(spec.Args, "--tensor-parallel-size", "${TP_SIZE}") ||
		!containsArgumentPair(spec.Args, "--pipeline-parallel-size", "${PP_SIZE}") {
		t.Fatalf("pipeline profile must reference both topology placeholders: %v", spec.Args)
	}
	accepted := ppuResolve(t, spec, 4)
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
	}{
		{name: "pipeline parallel placeholder removed", args: dropArgumentPair(spec.Args, "--pipeline-parallel-size", "${PP_SIZE}")},
		{name: "pipeline parallel pinned to a single stage", args: replaceArgumentValue(spec.Args, "--pipeline-parallel-size", "1")},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine,
				Params: deploy.Params{
					ModelPath: "/model", APIPort: 30000, TensorParallel: 4,
					TemplateArgs: test.args, TemplateEnv: spec.Env,
				},
				PlacementVariables: accepted.Variables,
				APIContract:        spec.API,
			})
			if err == nil {
				t.Fatal("a pipeline profile that no longer consumes all four assigned GPUs still launched")
			}
			if !strings.Contains(err.Error(), "but placement assigned") {
				t.Fatalf("error=%v, want a placement world-size rejection", err)
			}
		})
	}
}

// TestPPUPipelineProfileRejectsAMultiNodeLaunch pins the other side of the PP4
// contract. The catalog profile owns its own pipeline layout and the launch
// world size counts every node, so spreading the profile over two nodes would
// describe eight GPUs while the profile's own argv still describes four. That
// has to be refused rather than silently sized for the wrong world.
func TestPPUPipelineProfileRejectsAMultiNodeLaunch(t *testing.T) {
	_, spec := catalogSpec(t, "deepseek-ai/deepseek-v4-flash", "fp8-vllm-ppu-pp4-60d8d707")
	accepted := ppuResolve(t, spec, 4)
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	_, err = deploy.ResolveLaunch(deploy.ResolveLaunchInput{
		Engine: engine,
		Params: deploy.Params{
			ModelPath: "/model", APIPort: 30000, AssignedGPUs: 4, TensorParallel: 4,
			NNodes: 2, NodeRank: 0, TemplateArgs: spec.Args, TemplateEnv: spec.Env,
		},
		PlacementVariables: accepted.Variables, APIContract: spec.API,
	})
	if err == nil {
		t.Fatal("a four-GPU pipeline profile launched across two nodes without resizing its world")
	}
	if !strings.Contains(err.Error(), "but placement assigned 8") {
		t.Fatalf("error=%v, want a world-size rejection for the two-node world", err)
	}
}

func commandFlagCount(command []string, flag string) int {
	count := 0
	for _, token := range command {
		if token == flag || strings.HasPrefix(token, flag+"=") {
			count++
		}
	}
	return count
}

func commandFlagValue(command []string, flag string) string {
	for index, token := range command {
		if token == flag && index+1 < len(command) {
			return command[index+1]
		}
		if value, found := strings.CutPrefix(token, flag+"="); found {
			return value
		}
	}
	return ""
}

func dropArgumentPair(args []string, flag, value string) []string {
	out := make([]string, 0, len(args))
	for index := 0; index < len(args); index++ {
		if args[index] == flag && index+1 < len(args) && args[index+1] == value {
			index++
			continue
		}
		out = append(out, args[index])
	}
	return out
}

func replaceArgumentValue(args []string, flag, value string) []string {
	out := append([]string(nil), args...)
	for index := 0; index+1 < len(out); index++ {
		if out[index] == flag {
			out[index+1] = value
		}
	}
	return out
}

// TestPPUCardCountPinsExpressTopologyNotEvidence keeps the resolver pin from
// drifting back into an evidence claim. The card count a run happened to use
// belongs in the ledger; a resolver may only pin a count when the topology
// itself demands it, and a topology never demands exactly one card - pinning
// one is always "that is the only count we tried", which is what makes a
// profile undeployable on the larger machines the hardware is sold in.
//
// Every remaining pin must therefore be above one and must name its topology,
// so a reader can tell a fixed pipeline layout from a tested configuration.
func TestPPUCardCountPinsExpressTopologyNotEvidence(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	pins := 0
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if spec.GPUs.Vendor != "ppu" || spec.Placement == nil {
				continue
			}
			match := ppuPinnedCardCount.FindStringSubmatch(spec.Placement.Resolver)
			if match == nil {
				continue
			}
			// Single-device callable servers cannot shard across multiple GPUs
			// like vLLM/SGLang TP/PP engines, so pinning 1 card reflects a
			// runtime constraint rather than an untested-count claim.
			if spec.Engine == engines.Callable && match[1] == "1" {
				continue
			}
			pins++
			if match[1] == "1" {
				t.Errorf("%s/%s pins a single card; that is an evidence claim, not a topology", model.ModelID, spec.Name)
			}
			if !strings.Contains(spec.Name, "-tp") && !strings.Contains(spec.Name, "-pp") {
				t.Errorf("%s/%s pins %s cards but its name does not name the topology", model.ModelID, spec.Name, match[1])
			}
		}
	}
	if pins == 0 {
		t.Fatal("no PPU spec pins a card count; the rule would silently stop applying")
	}
}
