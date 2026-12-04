package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

func TestEditKVDiskUsesStoredLaunchSettings(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	model := automaticPlacementModel(t, st)
	created := httptest.NewRecorder()
	create := fmt.Sprintf(`{"name":"kv-disk-edit","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":{"kv_offloading_size":4}}`, model)
	h.createDeployment(created, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(create)))
	if created.Code != http.StatusCreated {
		t.Fatalf("create CPU tier = %d %s", created.Code, created.Body)
	}
	var dep dto.Deployment
	if err := json.Unmarshal(created.Body.Bytes(), &dep); err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	edit := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: "none"}
	edit.Deployment.QuickParams["kv_disk_offload"] = true
	if status, body := putEdit(t, h, dep.ID, edit, true); status != http.StatusBadRequest || !strings.Contains(body, `"key":"shared_kv_dir"`) {
		t.Errorf("enabling disk without its path = %d %s, want an error on shared_kv_dir", status, body)
	}

	preview := func(edit dto.DeployRequest, wantMount bool) {
		t.Helper()
		encoded, err := json.Marshal(dto.EvaluateRequest{DeployRequest: edit, DeploymentID: dep.ID})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(string(encoded))))
		var resp dto.EvaluateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || !resp.OK {
			t.Errorf("preview disk mount=%t: HTTP %d errors=%+v", wantMount, rec.Code, resp.Errors)
			return
		}
		if slices.ContainsFunc(resp.Mounts, func(m dto.EvaluateMount) bool {
			return m.Purpose == proto.MountPurposeKVDisk && m.Target == "/gwks553-kv"
		}) != wantMount {
			t.Errorf("mounts = %+v, want disk mount=%t", resp.Mounts, wantMount)
		}
	}
	edit.Deployment.QuickParams["shared_kv_dir"] = "/gwks553-kv"
	edit.Deployment.QuickParams["kv_disk_limit_gib"] = 16
	preview(edit.Deployment, true)
	if status, body := putEdit(t, h, dep.ID, edit, false); status != http.StatusOK {
		t.Fatalf("enable disk with the stored CPU tier = %d %s", status, body)
	}

	draft, _ = getDraft(t, h, dep.ID)
	edit = dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: "none"}
	edit.Deployment.QuickParams["kv_disk_limit_gib"] = 24
	preview(edit.Deployment, true)
	if status, body := putEdit(t, h, dep.ID, edit, false); status != http.StatusOK {
		t.Fatalf("edit disk limit with the stored disk settings = %d %s", status, body)
	}
	if draft, _ := getDraft(t, h, dep.ID); draft.Deployment.QuickParams["kv_disk_limit_gib"] != float64(24) {
		t.Errorf("disk limit was not saved: %v", draft.Deployment.QuickParams)
	}

	draft, _ = getDraft(t, h, dep.ID)
	edit = dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: "none"}
	withoutCPU := edit
	withoutCPU.Deployment.QuickParams = cloneAnyMap(edit.Deployment.QuickParams)
	delete(withoutCPU.Deployment.QuickParams, "kv_offloading_size")
	withoutCPU.Deployment.QuickParamsUnset = []string{"kv_offloading_size"}
	status, evaluated := evaluateForFieldErrors(t, h, mustJSONString(t, dto.EvaluateRequest{DeployRequest: withoutCPU.Deployment, DeploymentID: dep.ID}))
	fields := fieldErrorsOf(t, evaluated)
	if status != http.StatusOK || !slices.ContainsFunc(fields, func(field dto.FieldError) bool {
		return field.Field == "kv_disk_offload" && field.Code == "FIELD_INVALID"
	}) {
		t.Errorf("preview without the CPU tier = %d %+v, want a field error on kv_disk_offload", status, fields)
	}
	status, body := putEdit(t, h, dep.ID, withoutCPU, true)
	var refused struct {
		Code string `json:"code"`
	}
	if status != http.StatusBadRequest || json.Unmarshal([]byte(body), &refused) != nil || refused.Code != "BAD_REQUEST" {
		t.Errorf("remove the CPU tier with disk still enabled = %d %s", status, body)
	}
	edit.Deployment.QuickParamsUnset = []string{"kv_disk_offload", "shared_kv_dir", "kv_disk_limit_gib", "kv_offload_read_threads", "kv_offload_write_threads"}
	for _, key := range edit.Deployment.QuickParamsUnset {
		delete(edit.Deployment.QuickParams, key)
	}
	preview(edit.Deployment, false)
	if status, body := putEdit(t, h, dep.ID, edit, false); status != http.StatusOK {
		t.Fatalf("disable disk by explicitly clearing its fields = %d %s", status, body)
	}
	draft, _ = getDraft(t, h, dep.ID)
	for _, key := range edit.Deployment.QuickParamsUnset {
		if _, exists := draft.Deployment.QuickParams[key]; exists {
			t.Errorf("cleared disk setting %s returned in the draft: %v", key, draft.Deployment.QuickParams)
		}
	}
	if draft.Deployment.QuickParams["kv_offloading_size"] != float64(4) {
		t.Errorf("CPU tier changed when the disk tier was disabled: %v", draft.Deployment.QuickParams)
	}
}
