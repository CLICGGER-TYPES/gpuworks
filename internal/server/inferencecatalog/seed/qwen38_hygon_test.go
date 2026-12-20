package seed

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

func TestQwen38HygonProfilesRenderForTheirTarget(t *testing.T) {
	for _, tc := range []struct {
		chip, reportedName, backend string
		gib                         float64
		cpuOffload                  bool
	}{
		{"k100ai", "K100_AI", "triton", 65520.0 / 1024, true},
		{"bw1000", "BW1000", "aiter", 64, true},
		{"bw1100", "BW1100", "aiter", 96, false},
	} {
		t.Run(tc.chip, func(t *testing.T) {
			model, spec := catalogSpec(t, "qwen/qwen3.8-flash-next", "bf16-vllm-hygon-"+tc.chip+"-tp8")
			candidates := make([]chipmatch.Spec, 0, len(model.Specs))
			for _, candidate := range model.Specs {
				if candidate.Engine != spec.Engine {
					continue
				}
				candidates = append(candidates, chipmatch.Spec{
					Name:         candidate.Name,
					GPUs:         chipmatch.Predicate{Vendor: candidate.GPUs.Vendor, Name: candidate.GPUs.Name, CC: candidate.GPUs.CC, ArchID: candidate.GPUs.ArchID},
					Quantization: candidate.Weights.Quantization,
				})
			}
			selected := chipmatch.Select(chipmatch.ReportedGPU(tc.reportedName, "hygon", "", ""), candidates, nil)
			if !selected.Matched || selected.Ambiguous || selected.SpecIndex < 0 || candidates[selected.SpecIndex].Name != spec.Name {
				t.Fatalf("%s should uniquely select %s: %+v", tc.reportedName, spec.Name, selected)
			}
			gpu := placement.GPU{Vendor: "hygon", Count: 8, NNodes: 1, MinMemoryGiB: tc.gib}
			resolved, err := placement.Resolve(t.Context(), spec.Placement.Resolver, gpu)
			if err != nil || resolved.Reason != "" || resolved.Variables["TP_SIZE"] != int64(8) {
				t.Fatalf("supported topology: %+v, %v", resolved, err)
			}
			for _, unsupported := range []placement.GPU{
				{Count: 4, NNodes: 1, MinMemoryGiB: tc.gib},
				{Count: 8, NNodes: 2, MinMemoryGiB: tc.gib},
				{Count: 8, NNodes: 1, MinMemoryGiB: tc.gib / 2},
			} {
				result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, unsupported)
				if err != nil || result.Reason == "" {
					t.Errorf("unsupported topology %+v: %+v, %v", unsupported, result, err)
				}
			}
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(err)
			}
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine, Entrypoint: spec.Entrypoint, APIContract: spec.API, PlacementVariables: resolved.Variables,
				TemplateMemlockUnlimited: spec.MemlockUnlimited,
				Params: deploy.Params{Vendor: gpu.Vendor, AssignedGPUs: gpu.Count, TensorParallel: gpu.Count,
					ModelPath: "/model", APIPort: 30000, TemplateArgs: spec.Args, TemplateEnv: spec.Env},
			})
			if err != nil {
				t.Fatal(err)
			}
			cmd := append(slices.Clone(launch.Entrypoint), launch.Argv...)
			if len(cmd) < 3 || !slices.Equal(cmd[:3], []string{"vllm", "serve", "/model"}) ||
				commandFlagValue(cmd, "--tensor-parallel-size") != "8" || commandFlagValue(cmd, "--moe-backend") != tc.backend {
				t.Fatalf("unexpected launch command %v", cmd)
			}
			if slices.Contains(cmd, "--engram-config.cpu_offload=true") != tc.cpuOffload ||
				(commandFlagValue(launch.DockerArgs, "--ulimit") == "memlock=-1:-1") != tc.cpuOffload {
				t.Errorf("expected PLE CPU offload and unlimited memlock=%v, got %v with docker args %v", tc.cpuOffload, cmd, launch.DockerArgs)
			}
		})
	}
}

func TestQwen38HygonBW1000SGLang(t *testing.T) {
	for _, name := range []string{"w4a8-sglang-hygon-bw1000-tp4-ep4", "int8-sglang-hygon-bw1000-tp4"} {
		t.Run(name, func(t *testing.T) {
			_, spec := catalogSpec(t, "qwen/qwen3.8-flash-next", name)
			pred := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, Name: spec.GPUs.Name}
			for gpu, want := range map[string]bool{
				"Hygon DCU BW1000 64GB": true, "BW-1000": true, "BW_1000": true,
				"BW": false, "Hygon BW": false, "BW1100": false, "BW1000_X": false,
			} {
				if chipmatch.Evaluate(chipmatch.GPU{Name: gpu, Vendor: "hygon"}, pred).Matched != want {
					t.Errorf("unexpected match for %q", gpu)
				}
			}
			gpu := placement.GPU{Vendor: "hygon", Count: 4, NNodes: 1, MinMemoryGiB: 64}
			result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, gpu)
			if err != nil || result.Reason != "" || result.Variables["TP_SIZE"] != int64(4) {
				t.Fatalf("expected single-node TP4: %+v, %v", result, err)
			}
			for _, unsupported := range []placement.GPU{
				{Vendor: "hygon", Count: 8, NNodes: 1, MinMemoryGiB: 64},
				{Vendor: "hygon", Count: 4, NNodes: 2, MinMemoryGiB: 64},
			} {
				if got, err := placement.Resolve(t.Context(), spec.Placement.Resolver, unsupported); err != nil || got.Reason == "" {
					t.Fatalf("must reject %+v: %+v, %v", unsupported, got, err)
				}
			}
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(err)
			}
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine, Entrypoint: spec.Entrypoint, APIContract: spec.API, PlacementVariables: result.Variables,
				Params: deploy.Params{Vendor: gpu.Vendor, AssignedGPUs: 4, TensorParallel: 4,
					ModelPath: "/model", APIPort: 30000, TemplateArgs: spec.Args, TemplateEnv: spec.Env},
			})
			if err != nil {
				t.Fatal(err)
			}
			cmd := append(slices.Clone(launch.Entrypoint), launch.Argv...)
			if spec.Engine != "sglang" || commandFlagValue(cmd, "--tp-size") != "4" || commandFlagValue(cmd, "--context-length") != "1000000" {
				t.Fatalf("expected SGLang TP4 with 1M configured context: %v", cmd)
			}
			if name == "w4a8-sglang-hygon-bw1000-tp4-ep4" {
				if commandFlagValue(cmd, "--ep-size") != "4" || commandFlagValue(cmd, "--quantization") != "slimquant_w4a8_marlin" {
					t.Fatalf("missing W4A8 EP4 options: %v", cmd)
				}
			} else if slices.Contains(cmd, "--ep-size") || commandFlagValue(cmd, "--moe-runner-backend") != "aiter" {
				t.Fatalf("unexpected W8A8 options: %v", cmd)
			}
		})
	}
}
