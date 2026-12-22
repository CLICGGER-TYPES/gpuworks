package deployment

import (
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	offloadModelMeta = `{"model_type":"qwen3","num_hidden_layers":40,"hidden_size":5120,"num_attention_heads":40,"num_key_value_heads":8,"head_dim":128,"vocab_size":151936,"max_position_embeddings":40960,"torch_dtype":"bfloat16"}`
	engramModelMeta  = `{"model_type":"deepseek_v41","text_config":{"model_type":"deepseek_v41_text","num_hidden_layers":40,"hidden_size":5120,"num_attention_heads":64,"num_key_value_heads":1,"max_position_embeddings":1048576,"dtype":"bfloat16","engram_num_embeddings":[25165824,25165824],"engram_head_dim":256,"moe_intermediate_size":2304},"vision_config":{"hidden_size":1024}}`
	offloadTowerMeta = `{"model_type":"qwen3_vl","vocab_size":151936,"hidden_size":5120,"num_hidden_layers":40,"num_attention_heads":40,"vision_config":{"hidden_size":1152,"depth":27}}`
)

// A 27.5 GiB model on a 22.5 GiB card, automatic card choice: what decides is
// whether the estimate counts the weights vLLM keeps in host memory. Evaluate
// and create must reach the same verdict on the same figure.
func TestWholeCardEstimateDeductsCPUOffload(t *testing.T) {
	const gib = int64(1) << 30
	const engramTables = int64(2*25165824) * (256 + 8)
	for _, tc := range []struct {
		name      string
		meta      string
		quick     map[string]any
		extra     string
		fits      bool
		deducted  int64
		uncounted bool
	}{
		{name: "no offload", meta: offloadModelMeta},
		{name: "enough offload", meta: offloadModelMeta, quick: map[string]any{"cpu_offload_gb": 14}, fits: true, deducted: 14 * gib},
		{name: "offload stated as an argument", meta: offloadModelMeta, extra: "--cpu-offload-gb 14", fits: true, deducted: 14 * gib},
		{name: "too little offload", meta: offloadModelMeta, quick: map[string]any{"cpu_offload_gb": 4}, deducted: 4 * gib},
		{name: "model size of the fixed part unknown", quick: map[string]any{"cpu_offload_gb": 14}, uncounted: true},
		{name: "vision tower is not offloaded", meta: offloadTowerMeta, quick: map[string]any{"cpu_offload_gb": 14}, uncounted: true},
		{name: "engram tables in host memory", meta: offloadModelMeta, extra: `--engram-config '{"cpu_offload":true}'`, uncounted: true},
		{name: "sized engram tables in host memory", meta: engramModelMeta, extra: `--engram-config '{"cpu_offload":true}'`, deducted: engramTables, fits: true},
		{name: "sized engram tables and layer offload", meta: engramModelMeta, quick: map[string]any{"cpu_offload_gb": 14}, extra: "--engram-config.cpu_offload true", deducted: engramTables, fits: true, uncounted: true},
		{name: "engram placement left to vLLM", meta: engramModelMeta, uncounted: true},
		{name: "engram placement not stated", meta: engramModelMeta, extra: `--engram-config '{"use_thp":true}'`, uncounted: true},
		{name: "sized engram tables on the GPU", meta: engramModelMeta, extra: `--engram-config '{"cpu_offload":false}'`},
		{name: "offload limited to named parameters", meta: offloadModelMeta, quick: map[string]any{"cpu_offload_gb": 14}, extra: "--cpu-offload-params experts", uncounted: true},
		{name: "prefetch backend ignores the budget", meta: offloadModelMeta, quick: map[string]any{"cpu_offload_gb": 14}, extra: "--offload-backend=prefetch --offload-group-size 8", uncounted: true},
		{name: "explicit uva backend keeps the budget", meta: offloadModelMeta, quick: map[string]any{"cpu_offload_gb": 14}, extra: "--offload-backend uva", fits: true, deducted: 14 * gib},
		{name: "engram tables on the GPU", meta: offloadModelMeta, extra: `--engram-config '{"cpu_offload":false}'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, req := dgpuPreflightRig(t, strings.ReplaceAll(t.Name(), "/", "_"), 1, "vllm", "vllm/vllm-openai:v0.34.0", `[]`, accelerator.VendorNVIDIA)
			if err := s.d.Store.UpdateNodeStatus("dgpu-node", proto.NodeStatus{
				Sys:  proto.SysInfo{Hostname: "dgpu-node", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "13.0", RuntimeDriver: "docker"},
				GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-A10", Name: "NVIDIA A10", Vendor: "nvidia", ArchID: "sm_86", ComputeCapability: "8.6", MemoryTotalBytes: 23028 << 20, Healthy: true}},
			}); err != nil {
				t.Fatal(err)
			}
			model, err := s.d.Store.UpsertModel(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen3-14B", Name: "qwen3-14b", Arch: "qwen3", WeightBytes: 29_536_614_400, Meta: tc.meta})
			if err != nil {
				t.Fatal(err)
			}
			req.ModelID, req.TemplateID, req.TemplateSpecName, req.TemplateSpecSource = model.ID, 0, "", ""
			req.Engine, req.Image, req.VRAMLimitGiB = "vllm", "vllm/vllm-openai:v0.34.0", 0
			req.Placement.TP = degree(1)
			req.QuickParams = map[string]any{"gpu_memory_utilization": 0.86, "max_model_len": 1024, "dtype": "bfloat16"}
			for key, value := range tc.quick {
				req.QuickParams[key] = value
			}
			req.ExtraArgs = tc.extra

			resp, err := s.Evaluate(t.Context(), store.DefaultTenantID, dto.EvaluateRequest{DeployRequest: req})
			plan, planned := resp.Plan.(scheduler.Result)
			if err != nil || !planned || resp.Breakdown == nil {
				t.Fatalf("evaluate: %+v errors=%+v err=%v", resp, resp.Errors, err)
			}
			b := resp.Breakdown
			if plan.OK != tc.fits || b.Fits != tc.fits {
				t.Errorf("evaluate: plan=%t breakdown=%t, want %t (%+v)", plan.OK, b.Fits, tc.fits, plan.Message)
			}
			if b.CPUOffloadBytesPerGPU != tc.deducted || b.OffloadUncounted != tc.uncounted {
				t.Errorf("deducted %d uncounted %t, want %d and %t", b.CPUOffloadBytesPerGPU, b.OffloadUncounted, tc.deducted, tc.uncounted)
			}
			if want := b.WeightBytes - tc.deducted + b.MMEncoderBytes + b.ReserveBytes; b.PerGPUBytes != want || b.StartupFixedBytes != want {
				t.Errorf("per GPU %d, startup %d, want %d", b.PerGPUBytes, b.StartupFixedBytes, want)
			}

			_, err = s.Create(t.Context(), testCaller, req)
			var failure *messages.ProductError
			if tc.fits && err != nil {
				t.Errorf("create refused what evaluate accepted: %v", err)
			}
			if !tc.fits && (!errors.As(err, &failure) || failure.Code() != messages.ErrorDeploymentNeverFits) {
				t.Errorf("create = %v, want %s", err, messages.ErrorDeploymentNeverFits)
			}
		})
	}
}
