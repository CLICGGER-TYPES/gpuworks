package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// AMD needs an explicit card set at launch. A recipe whose placement rule
// takes two cards and does not fit has no set yet, and the refusal must be the
// schedule's own reason (the cards are too small), not a request to select
// devices, which automatic placement does by itself.
func TestAMDTemplateThatDoesNotFitSaysWhy(t *testing.T) {
	r := newAutoRig(t, 1)
	status := nodeStatusTwoGPUs("au-1", 1)
	status.Sys.GPUVendor, status.Sys.Framework, status.Sys.FrameworkVersion = "amd", "rocm", "10.0"
	status.Sys.OS, status.Sys.RuntimeDriver = "linux", "docker"
	for index := range status.GPUs {
		status.GPUs[index] = proto.GPUInfo{Index: index, Name: "Radeon AI PRO R9700", Vendor: "amd", ArchID: "gfx1201", MemoryTotalBytes: 32 << 30, Healthy: true}
	}
	if err := r.st.UpdateNodeStatus("au-1", status); err != nil {
		t.Fatal(err)
	}
	resolver := `{"language":"starlark","resolver":"def resolve(gpu):\n    if gpu.count != 2:\n        return reject(\"this recipe runs on exactly 2 GPUs\")\n    return {\"GPU_COUNT\": 2, \"TP_SIZE\": 2, \"SP_DEGREE\": 1}\n"}`
	if err := r.st.ReconcileInferenceCatalog([]store.InferenceModel{{ModelID: "org/auto", DisplayTitle: "Two AMD cards", Source: "upstream",
		Specs: []store.InferenceSpecRow{{Name: "amd-2x", Engine: "vllm", Scenario: "throughput",
			Image: "gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0-r2", Quantization: "bf16", WeightBytes: 626 << 30,
			WeightSources: `[{"provider":"huggingface","repo_id":"org/auto","revision":"main"}]`,
			GPUs:          `{"vendor":"amd"}`, Args: `[]`, Placement: resolver}}}}); err != nil {
		t.Fatal(err)
	}
	stored, err := r.st.InferenceModelByModelID("org/auto")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.DB().Exec("UPDATE models SET weight_bytes = ?", int64(626)<<30).Error; err != nil {
		t.Fatal(err)
	}
	rec := r.do(r.session, http.MethodPost, "/api/v1/deployments", jsonOf(t, map[string]any{
		"name": "amd-2x", "served_name": "amd-2x", "template_id": stored.ID, "template_spec_name": "amd-2x",
		"placement_mode": "auto", "quick_params": map[string]any{},
	}))
	var refusal struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest || refusal.Code != "DEPLOYMENT_NEVER_FITS" || refusal.Params["reason"] != "no_fit" {
		t.Fatalf("create = %d %s, want DEPLOYMENT_NEVER_FITS for no_fit", rec.Code, rec.Body)
	}
}
