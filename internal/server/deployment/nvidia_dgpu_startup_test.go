package deployment

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestNVIDIAVLLMDGPUStartupBudget(t *testing.T) {
	const image = "vllm/vllm-openai:v0.34.0"
	const backend = accelerator.BackendNVIDIALogical
	const reason = "dgpu_startup_budget_exceeded"
	for _, tc := range []struct {
		name               string
		quota, utilization float64
		overrides          map[string]any
		fits               bool
	}{
		{"original quota", 8, 0.90, nil, false},
		{"lower utilization", 8, 0.50, nil, false},
		{"larger quota with too small a budget", 10, 0.50, nil, false},
		{"larger quota with enough budget", 10, 0.90, nil, true},
		{"whole card", 0, 0.90, nil, true},
		{"explicit cache budget", 10, 0.50, map[string]any{"kv_cache_memory_bytes": 128 << 20}, true},
		{"insufficient offloaded weights", 8, 0.90, map[string]any{"cpu_offload_gb": 0.5}, false},
		{"offloaded weights", 8, 0.90, map[string]any{"cpu_offload_gb": 2}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, req := dgpuPreflightRig(t, strings.ReplaceAll(t.Name(), "/", "_"), 1, "vllm", image, `["--max-model-len","2048"]`, accelerator.VendorNVIDIA)
			if err := s.d.Store.UpdateNodeStatus("dgpu-node", proto.NodeStatus{
				Sys: proto.SysInfo{
					Hostname: "dgpu-node", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda",
					FrameworkVersion: "13.0", RuntimeDriver: "docker", PartitionSafetyProtocol: 1,
					PartitionAssets: []proto.AssetReport{{Backend: backend, Root: "/assets", Files: []string{"libvgpu.so"}}},
					PartitionProbes: []proto.PartitionProbeResult{{Backend: backend, GPUIndex: new(int), Status: proto.PartitionProbePassed}},
				},
				GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-3090", Name: "NVIDIA GeForce RTX 3090", Vendor: "nvidia", ArchID: "sm_86", ComputeCapability: "8.6", MemoryTotalBytes: 24 << 30, Healthy: true}},
			}); err != nil {
				t.Fatal(err)
			}
			// The original model artifact is about 7.5 GiB. Removing the FP8
			// fixture template keeps this on the actual BF16 path for a 3090.
			model, err := s.d.Store.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-4B-Instruct-2507", Name: "qwen3-4b", Arch: "qwen3", WeightBytes: (7 << 30) + (512 << 20)})
			if err != nil {
				t.Fatal(err)
			}
			req.ModelID, req.TemplateID, req.TemplateSpecName, req.TemplateSpecSource = model.ID, 0, "", ""
			req.Engine, req.Image, req.VRAMLimitGiB = "vllm", image, tc.quota
			req.Placement.TP, req.Placement.GPUs = degree(1), []int{0}
			req.QuickParams = map[string]any{"gpu_memory_utilization": tc.utilization, "max_model_len": 2048, "dtype": "bfloat16"}
			for key, value := range tc.overrides {
				req.QuickParams[key] = value
			}
			if tc.quota > 0 {
				req.PartitionBackend = backend
			}

			resp, err := s.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
			plan, planned := resp.Plan.(scheduler.Result)
			if err != nil || !planned || resp.OK != tc.fits || plan.OK != tc.fits {
				t.Fatalf("evaluate: ok=%t plan=%+v errors=%+v err=%v, want fit=%t", resp.OK, resp.Plan, resp.Errors, err, tc.fits)
			}
			_, err = s.Create(t.Context(), testCaller, req)
			if tc.fits {
				if err != nil {
					t.Fatalf("create refused a fitting request: %v", err)
				}
				return
			}
			if plan.Message.Code != reason {
				t.Fatalf("evaluate must name the slice budget: %+v", plan.Message)
			}
			if plan.Message.Params["budget_gib"] != fmt.Sprintf("%.1f", tc.quota*tc.utilization) {
				t.Fatalf("startup budget must use the slice's capacity: %+v", plan.Message.Params)
			}
			var failure *messages.ProductError
			if KindOf(err) != KindInvalid || !errors.As(err, &failure) || failure.Params()["reason"] != reason {
				t.Fatalf("create must refuse with the same slice budget reason: %v", err)
			}
			if rows, err := s.d.Store.ListDeployments(); err != nil || len(rows) > 0 {
				t.Fatalf("refusal persisted %d deployments: %v", len(rows), err)
			}
		})
	}
}

// TestNVIDIASGLangDGPUStartupBudget verifies SGLang applies the same dGPU
// startup budget check against the slice's effective mem_fraction_static share.
func TestNVIDIASGLangDGPUStartupBudget(t *testing.T) {
	const image = "lmsysorg/sglang:v0.5.9"
	const backend = accelerator.BackendNVIDIALogical
	const reason = "dgpu_startup_budget_exceeded"
	for _, tc := range []struct {
		name               string
		quota, utilization float64
		fits               bool
	}{
		{"quota too small for weights and reserve", 8, 0.88, false},
		{"larger quota with too small a fraction", 10, 0.50, false},
		{"larger quota with enough budget", 10, 0.88, true},
		{"whole card", 0, 0.88, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, req := dgpuPreflightRig(t, strings.ReplaceAll(t.Name(), "/", "_"), 1, "sglang", image, `["--context-length","2048"]`, accelerator.VendorNVIDIA)
			if err := s.d.Store.UpdateNodeStatus("dgpu-node", proto.NodeStatus{
				Sys: proto.SysInfo{
					Hostname: "dgpu-node", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda",
					FrameworkVersion: "13.0", RuntimeDriver: "docker", PartitionSafetyProtocol: 1,
					PartitionAssets: []proto.AssetReport{{Backend: backend, Root: "/assets", Files: []string{"libvgpu.so"}}},
					PartitionProbes: []proto.PartitionProbeResult{{Backend: backend, GPUIndex: new(int), Status: proto.PartitionProbePassed}},
				},
				GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-3090", Name: "NVIDIA GeForce RTX 3090", Vendor: "nvidia", ArchID: "sm_86", ComputeCapability: "8.6", MemoryTotalBytes: 24 << 30, Healthy: true}},
			}); err != nil {
				t.Fatal(err)
			}
			model, err := s.d.Store.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-4B-Instruct-2507", Name: "qwen3-4b", Arch: "qwen3", WeightBytes: (7 << 30) + (512 << 20)})
			if err != nil {
				t.Fatal(err)
			}
			req.ModelID, req.TemplateID, req.TemplateSpecName, req.TemplateSpecSource = model.ID, 0, "", ""
			req.Engine, req.Image, req.VRAMLimitGiB = "sglang", image, tc.quota
			req.Placement.TP, req.Placement.GPUs = degree(1), []int{0}
			req.QuickParams = map[string]any{"gpu_memory_utilization": tc.utilization, "max_model_len": 2048, "dtype": "bfloat16"}
			if tc.quota > 0 {
				req.PartitionBackend = backend
			}

			resp, err := s.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
			plan, planned := resp.Plan.(scheduler.Result)
			if err != nil || !planned || resp.OK != tc.fits || plan.OK != tc.fits {
				t.Fatalf("evaluate: ok=%t plan=%+v errors=%+v err=%v, want fit=%t", resp.OK, resp.Plan, resp.Errors, err, tc.fits)
			}
			_, err = s.Create(t.Context(), testCaller, req)
			if tc.fits {
				if err != nil {
					t.Fatalf("create refused a fitting request: %v", err)
				}
				return
			}
			if plan.Message.Code != reason {
				t.Fatalf("evaluate must name the slice budget: %+v", plan.Message)
			}
			var failure *messages.ProductError
			if KindOf(err) != KindInvalid || !errors.As(err, &failure) || failure.Params()["reason"] != reason {
				t.Fatalf("create must refuse with the same slice budget reason: %v", err)
			}
		})
	}
}
