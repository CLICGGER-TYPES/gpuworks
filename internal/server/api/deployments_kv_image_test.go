package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The shipped image catalog declares what the Hygon vLLM images do with KV
// offload (ADR 0098), and evaluation and creation hold a deployment to it:
// the 0.21.0 image has no memory tier (GWKS-592), and the 0.18.1 image runs
// it with the hybrid KV cache manager off, which the preview's command shows.
func TestHygonVLLMImagesHoldKVOffloadToTheirCatalogDeclaration(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "hygon_kv_image_declaration"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := imagecatalog.SyncSeed(st.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-0.6B", Revision: "main", Name: "qwen", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	h := evaluateFieldErrorFixture(t, st)
	if err := st.UpdateNodeStatus("field-errors-node", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "field-errors-node", Arch: "amd64", Kernel: "4.18.0-425.19.2.13.g1df7bad71f0a.el8.x86_64", GPUVendor: "hygon", Framework: "dtk", FrameworkVersion: "26.04"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "K100_AI", Vendor: "hygon", ArchID: "K100_AI", MemoryTotalBytes: 64 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	request := func(image string) string {
		return fmt.Sprintf(`{"name":"hygon-kv","model_id":%d,"node_uuid":"field-errors-node","engine":"vllm","image":%q,"quick_params":{"kv_offloading_size":2,"max_model_len":2048,"gpu_memory_utilization":0.3}}`, model.ID, image)
	}

	const code = "KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE"
	body := request("gpuworks/gpuworks-runner:dtk26.04-vllm0.21.0-r4")
	status, raw := evaluateForFieldErrors(t, h, body)
	if status != http.StatusOK || string(raw["ok"]) != "false" {
		t.Fatalf("0.21.0: status=%d ok=%s errors=%s", status, raw["ok"], raw["errors"])
	}
	found := false
	for _, e := range fieldErrorsOf(t, raw) {
		if e.Code == code && e.Field == "kv_offloading_size" && e.Params["tier"] == "memory" && e.Params["image"] == "gpuworks/gpuworks-runner:dtk26.04-vllm0.21.0-r4" {
			found = true
		}
	}
	if !found {
		t.Fatalf("0.21.0: missing %s on kv_offloading_size: %s", code, raw["errors"])
	}
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), code) {
		t.Fatalf("0.21.0 create: status=%d body=%s", rec.Code, rec.Body.String())
	}

	status, raw = evaluateForFieldErrors(t, h, request("gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2"))
	if status != http.StatusOK || string(raw["ok"]) != "true" {
		t.Fatalf("0.18.1: status=%d ok=%s errors=%s", status, raw["ok"], raw["errors"])
	}
	if !strings.Contains(string(raw["argv"]), `"--disable-hybrid-kv-cache-manager"`) {
		t.Fatalf("0.18.1: the preview argv does not show the flag the image needs: %s", raw["argv"])
	}
}
