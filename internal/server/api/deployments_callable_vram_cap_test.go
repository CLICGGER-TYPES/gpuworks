package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestEvaluateCallableTemplateWithOver90PercentPlacementContractFits(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "callable_over_90_eval"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	h := &apiHandlers{d: Deps{Store: st}}
	const catalogYAML = `models:
- model_id: deepseek/v4.1-flash-maya
  display_title: DeepSeek V4.1 Flash Maya
  specs:
  - name: maya-4090-48g
    engine: callable
    image: registry.example/maya:latest
    weight_bytes: 64424509440
    weights:
      quantization: q4
      sources:
      - huggingface: deepseek/v4.1-flash-maya
    gpus: {vendor: nvidia, cc: ">=8.6"}
    args: ["--port", "${API_PORT}"]
    placement:
      language: starlark
      resolver: |
        def resolve(gpu):
            return accept(gpu_memory_mib_per_device=45056)
    api:
      health_endpoint: /health
      operations:
      - type: openai.chat
`
	imp := httptest.NewRecorder()
	h.importInferenceTemplates(imp, httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/import", strings.NewReader(catalogYAML)))
	if imp.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", imp.Code, imp.Body.String())
	}
	tpl, err := st.InferenceModelByModelID("deepseek/v4.1-flash-maya")
	if err != nil {
		t.Fatal(err)
	}

	registerCardNode := func(uuid string, memBytes int64) {
		t.Helper()
		if _, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateNodeStatus(uuid, proto.NodeStatus{
			Sys: proto.SysInfo{
				Hostname: uuid, Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "13.0",
			},
			GPUs: []proto.GPUInfo{{
				Index: 0, UUID: "gpu-" + uuid, Name: "NVIDIA GeForce RTX 4090", Vendor: "nvidia",
				ArchID: "sm_89", ComputeCapability: "8.9", MemoryTotalBytes: memBytes, Healthy: true,
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	const (
		rtx4090Bytes = int64(49140) << 20
		small40GiB   = int64(40) << 30
	)
	registerCardNode("node-4090-48g", rtx4090Bytes)
	registerCardNode("node-40g", small40GiB)

	type wireEval struct {
		OK        bool               `json:"ok"`
		Breakdown estimate.Breakdown `json:"breakdown"`
		Plan      scheduler.Result   `json:"plan"`
	}
	evaluate := func(nodeUUID string) wireEval {
		t.Helper()
		body := fmt.Sprintf(`{"template_id":%d,"template_spec_source":"user","template_spec_name":"maya-4090-48g","node_uuid":%q,"quick_params":{},"placement":{}}`, tpl.ID, nodeUUID)
		rec := httptest.NewRecorder()
		h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("evaluate %s status=%d body=%s", nodeUUID, rec.Code, rec.Body.String())
		}
		var resp wireEval
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode evaluate %s: %v", nodeUUID, err)
		}
		return resp
	}

	fit := evaluate("node-4090-48g")
	if !fit.OK || !fit.Plan.OK || fit.Plan.Plan == nil || fit.Plan.Plan.PerGPUBytes != 45056<<20 {
		t.Fatalf("evaluate on RTX 4090 48G = %+v, want OK with 45056 MiB", fit)
	}
	if !fit.Breakdown.Fits || fit.Breakdown.CapacityBytes != rtx4090Bytes || fit.Breakdown.GPUMemUtil != 1 {
		t.Fatalf("evaluate breakdown on RTX 4090 48G = %+v, want Fits=true CapacityBytes=%d GPUMemUtil=1", fit.Breakdown, rtx4090Bytes)
	}

	noFit := evaluate("node-40g")
	if noFit.OK || noFit.Plan.OK || noFit.Plan.Message.Code != scheduler.ReasonNoFit {
		t.Fatalf("evaluate on 40 GiB node = %+v, want no_fit", noFit)
	}
	if noFit.Breakdown.Fits || noFit.Breakdown.CapacityBytes != small40GiB {
		t.Fatalf("evaluate breakdown on 40 GiB node = %+v, want Fits=false CapacityBytes=%d", noFit.Breakdown, small40GiB)
	}
}
