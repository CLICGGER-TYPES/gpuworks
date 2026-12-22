package seed

import (
	"slices"
	"strconv"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

func TestQwen38HygonProfilesRenderForTheirTarget(t *testing.T) {
	for _, tc := range []struct {
		name, reportedName, quant, backend string
		cards, tp, dp                      int
		gib                                float64
		cpuOffload                         bool
	}{
		{"bf16-vllm-hygon-k100ai-tp8", "K100_AI", "bf16", "triton", 8, 8, 1, 65520.0 / 1024, true},
		{"bf16-vllm-hygon-bw1000-tp8", "BW1000", "bf16", "aiter", 8, 8, 1, 64, true},
		{"bf16-vllm-hygon-bw1100-tp8", "BW1100", "bf16", "aiter", 8, 8, 1, 96, false},
		{"w4a8-vllm-hygon-k100ai-dp4-ep4", "K100_AI", "w4a8", "triton", 4, 1, 4, 65520.0 / 1024, true},
		{"w4a8-vllm-hygon-k100ai-tp4-ep4", "K100_AI", "w4a8", "triton", 4, 4, 1, 65520.0 / 1024, false},
		{"int8-vllm-hygon-k100ai-tp4", "K100_AI", "int8", "triton", 4, 4, 1, 65520.0 / 1024, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, spec := catalogSpec(t, "qwen/qwen3.8-flash-next", tc.name)
			// The W4A8 profiles share a checkpoint. Keep the vendor recipe first.
			var all, candidates []chipmatch.Spec
			for _, candidate := range model.Specs {
				if candidate.Engine != spec.Engine {
					continue
				}
				row := chipmatch.Spec{
					Name:         candidate.Name,
					GPUs:         chipmatch.Predicate{Vendor: candidate.GPUs.Vendor, Name: candidate.GPUs.Name, CC: candidate.GPUs.CC, ArchID: candidate.GPUs.ArchID},
					Quantization: candidate.Weights.Quantization,
				}
				all = append(all, row)
				if row.Quantization == tc.quant {
					candidates = append(candidates, row)
				}
			}
			reported := chipmatch.ReportedGPU(tc.reportedName, "hygon", "", "")
			// K100_AI now requires an explicit profile. Keep BF16 first in the
			// catalog and the two BW matches unambiguous.
			if tc.quant == "bf16" {
				first := chipmatch.Select(reported, all, nil)
				if !first.Matched || first.SpecIndex < 0 || all[first.SpecIndex].Name != spec.Name ||
					first.Ambiguous != (tc.reportedName == "K100_AI") {
					t.Fatalf("unexpected chip-only match for %s: %+v", tc.reportedName, first)
				}
			}
			selected := chipmatch.Select(reported, candidates, nil)
			wantName := spec.Name
			multiple := tc.reportedName == "K100_AI" && tc.quant == "w4a8"
			if multiple {
				wantName = "w4a8-vllm-hygon-k100ai-dp4-ep4"
			}
			if !selected.Matched || selected.Ambiguous != multiple || selected.SpecIndex < 0 || candidates[selected.SpecIndex].Name != wantName {
				t.Fatalf("unexpected selection for %s, want %s: %+v", tc.reportedName, wantName, selected)
			}
			gpu := placement.GPU{Vendor: "hygon", Count: tc.cards, NNodes: 1, MinMemoryGiB: tc.gib}
			resolved, err := placement.Resolve(t.Context(), spec.Placement.Resolver, gpu)
			if err != nil || resolved.Reason != "" || resolved.Variables["TP_SIZE"] != int64(tc.tp) || resolved.Variables["GPU_COUNT"] != int64(tc.cards) {
				t.Fatalf("supported topology: %+v, %v", resolved, err)
			}
			if tc.name == "w4a8-vllm-hygon-k100ai-tp4-ep4" && resolved.GPUMemoryMiBPerDevice != 61440 {
				t.Fatalf("W4A8 TP4 per-card admission = %d MiB, want 61440", resolved.GPUMemoryMiBPerDevice)
			}
			for _, unsupported := range []placement.GPU{
				{Count: tc.cards / 2, NNodes: 1, MinMemoryGiB: tc.gib},
				{Count: tc.cards * 2, NNodes: 1, MinMemoryGiB: tc.gib},
				{Count: tc.cards, NNodes: 2, MinMemoryGiB: tc.gib},
				{Count: tc.cards, NNodes: 1, MinMemoryGiB: tc.gib / 2},
			} {
				result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, unsupported)
				if err != nil || result.Reason == "" {
					t.Errorf("unsupported topology %+v: %+v, %v", unsupported, result, err)
				}
			}
			dp, err := deploy.PlacementDataParallel(spec.Engine, 0, spec.Args, nil)
			if err != nil || dp != tc.dp || tc.tp*dp != gpu.Count {
				t.Fatalf("placement TP%d DP%d on %d cards: %v", tc.tp, dp, gpu.Count, err)
			}
			engine, err := deploy.SelectEngine(spec.Engine)
			if err != nil {
				t.Fatal(err)
			}
			launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine, Entrypoint: spec.Entrypoint, APIContract: spec.API, PlacementVariables: resolved.Variables,
				TemplateMemlockUnlimited: spec.MemlockUnlimited,
				Params: deploy.Params{Vendor: gpu.Vendor, AssignedGPUs: gpu.Count, TensorParallel: tc.tp, DataParallel: dp,
					ModelPath: "/model", APIPort: 30000, TemplateArgs: spec.Args, TemplateEnv: spec.Env},
			})
			if err != nil {
				t.Fatal(err)
			}
			cmd := append(slices.Clone(launch.Entrypoint), launch.Argv...)
			if len(cmd) < 3 || !slices.Equal(cmd[:3], []string{"vllm", "serve", "/model"}) ||
				commandFlagValue(cmd, "--tensor-parallel-size") != strconv.Itoa(tc.tp) || commandFlagValue(cmd, "--moe-backend") != tc.backend {
				t.Fatalf("unexpected launch command %v", cmd)
			}
			if tc.cards == 4 {
				if commandFlagValue(cmd, "--speculative-config.method") != "mtp" ||
					commandFlagValue(cmd, "--speculative-config.num_speculative_tokens") != "3" ||
					slices.Contains(cmd, "--engram-config.embedding_across_dp=true") != (tc.dp > 1) ||
					spec.Env["VLLM_ENGINE_READY_TIMEOUT_S"] != "3600" ||
					!slices.Contains(cmd, "--enable-mamba-fine-grained-prefix-cache") {
					t.Errorf("missing K100_AI quantized profile settings: %v", cmd)
				}
				if deploy.ExpertParallelAcrossReplicas(spec.Engine, cmd, nil) != (tc.quant == "w4a8") ||
					(dp > 1 && commandFlagValue(cmd, "--data-parallel-size") != strconv.Itoa(dp)) {
					t.Errorf("unexpected expert or data parallelism: %v", cmd)
				}
				if !tc.cpuOffload && (commandFlagValue(cmd, "--max-model-len") != "32768" ||
					commandFlagValue(cmd, "--max-num-seqs") != "2" || commandFlagValue(cmd, "--gpu-memory-utilization") != "0.85") {
					t.Error("device-resident W4A8 needs bounded KV allocation and concurrency")
				}
				if !tc.cpuOffload && (!slices.Contains(cmd, "--engram-config.cpu_offload=false") ||
					spec.Env["VLLM_HCU_PLE_PREFETCH_STREAM"] != "0") {
					t.Errorf("expected device-resident PLE with CPU prefetch disabled: %v", cmd)
				}
				if spec.Env["VLLM_HCU_USE_CUSTOM_OPS"] != "0" {
					t.Error("K100_AI requires the compatible operator path")
				}
				if tc.quant == "int8" && (commandFlagValue(cmd, "--dtype") != "bfloat16" ||
					commandFlagValue(cmd, "--gpu-memory-utilization") != "0.80") {
					t.Errorf("unexpected W8A8 settings: %v", cmd)
				}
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
