package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// GWKS-546: an Ascend deployment stored before the engine's own KV tiers
// were refused there still holds kv_offloading_size, and the Ascend profile
// no longer publishes the key, so the form has no control for it. An edit
// gets out of it the way the form's edit does for any stored key it no
// longer states: the key is left out and named in quick_params_unset. The
// server takes that edit, shows the removal as its change and stores the
// row without the tier. The draft sent back as it is, tier included, is
// still refused with the target's code: nothing is dropped behind the
// operator's back.
func TestAnEditRemovesAKVTierItsTargetNoLongerOffers(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "api_kv_unpublished_edit"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-4B", Revision: "main", Name: "qwen", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterNode("node-ascend", store.HashToken("t"), "node-ascend"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus("node-ascend", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "ascend", OS: "linux", Arch: "arm64", RuntimeDriver: "docker", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "9.2"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "Ascend 910B4", Vendor: "ascend", ArchID: "910B4", MemoryTotalBytes: 32 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	body := fmt.Sprintf(`{"name":"old-tier","model_id":%d,"node_uuid":"node-ascend","engine":"vllm","image":"gpuworks/gpuworks-runner:cann9.2-910b-vllm0.32.0rc1-r1","quick_params":{"max_model_len":2048}}`, model.ID)
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	deps, err := st.ListDeployments()
	if err != nil || len(deps) != 1 {
		t.Fatalf("deployments = %v %v", deps, err)
	}
	id := deps[0].ID
	if err := st.SetDeploymentState(id, store.DeployStopped); err != nil {
		t.Fatal(err)
	}
	stored := strings.Replace(deps[0].QuickParams, "{", `{"kv_offloading_size":8,`, 1)
	if err := st.DB().Table("deployments").Where("id = ?", id).Update("quick_params", stored).Error; err != nil {
		t.Fatal(err)
	}

	draft, _ := getDraft(t, h, id)
	if draft.Deployment.QuickParams["kv_offloading_size"] != float64(8) {
		t.Fatalf("the draft does not show the stored tier: %v", draft.Deployment.QuickParams)
	}
	// Restated with a change elsewhere, the tier is what the target refuses.
	restated := draft.Deployment
	restated.QuickParams = cloneAnyMap(restated.QuickParams)
	restated.QuickParams["kv_offloading_size"] = 16
	status, raw := putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: restated, BaseRevision: draft.Revision}, true)
	refusal := decodeRefusal(t, raw)
	if status != http.StatusBadRequest || refusal.Code != messages.ErrorKVOffloadBackendUnsupportedOnTarget || refusal.Params["backend"] != "native" || refusal.Params["vendor"] != "Ascend" {
		t.Fatalf("an edit that states the tier = %d %s, want 400 %s", status, raw, messages.ErrorKVOffloadBackendUnsupportedOnTarget)
	}

	// What the form sends for a stored key its profile no longer publishes.
	edit := draft.Deployment
	edit.QuickParams = cloneAnyMap(edit.QuickParams)
	delete(edit.QuickParams, "kv_offloading_size")
	edit.QuickParamsUnset = []string{"kv_offloading_size"}
	for _, dryRun := range []bool{true, false} {
		status, raw = putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
		if status != http.StatusOK {
			t.Fatalf("an edit that removes the tier (dry run %v) = %d %s", dryRun, status, raw)
		}
		changes := decodeEditResult(t, raw).Plan.Changes
		if dryRun {
			changes = decodePlan(t, raw).Changes
		}
		if len(changes) != 1 || changes[0].Field != "quick_params.kv_offloading_size" || changes[0].From != "8" || changes[0].To != "" {
			t.Fatalf("changes (dry run %v) = %+v, want the tier's removal alone: %s", dryRun, changes, raw)
		}
	}
	row, err := st.GetDeployment(id)
	if err != nil || strings.Contains(row.QuickParams, "kv_offloading_size") || !strings.Contains(row.QuickParams, `"max_model_len":2048`) {
		t.Fatalf("stored quick_params = %s (%v), want the tier gone and the rest kept", row.QuickParams, err)
	}
	after, _ := getDraft(t, h, id)
	if _, stated := after.Deployment.QuickParams["kv_offloading_size"]; stated {
		t.Fatalf("the draft still states the tier: %v", after.Deployment.QuickParams)
	}
}
