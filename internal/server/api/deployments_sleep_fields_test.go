package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestSleepFieldsInQuickParamsNameTheirRequestFields(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	dep := editableDeployment(t, h, modelID)
	draft, _ := getDraft(t, h, dep.ID)
	for _, tc := range []struct {
		key, use string
		value    any
	}{
		{key: "sleepable", use: "sleepable", value: true},
		{key: "env_unset", use: "container_overrides.env_unset", value: []string{"HF_HUB_OFFLINE"}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			field := "quick_params." + tc.key
			quick, err := json.Marshal(map[string]any{tc.key: tc.value})
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"name":"misplaced-sleep","served_name":"misplaced-sleep","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":%s}`, modelID, quick)
			t.Run("create", func(t *testing.T) {
				rec := httptest.NewRecorder()
				h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
				refusal := decodeRefusal(t, rec.Body.String())
				if rec.Code != http.StatusBadRequest || refusal.Code != ErrorRequestFieldMisplaced || refusal.Params["field"] != field || refusal.Params["use"] != tc.use {
					t.Fatalf("create = %d %s, want %s on %s using %s", rec.Code, rec.Body, ErrorRequestFieldMisplaced, field, tc.use)
				}
			})
			t.Run("evaluate", func(t *testing.T) {
				status, preview := evaluateForFieldErrors(t, h, body)
				errors := fieldErrorsOf(t, preview)
				if status != http.StatusOK || string(preview["ok"]) != "false" || len(errors) != 1 ||
					errors[0].Field != field || errors[0].Code != ErrorRequestFieldMisplaced || errors[0].Params["use"] != tc.use {
					t.Fatalf("evaluate = %d ok=%s errors=%+v", status, preview["ok"], errors)
				}
			})
			t.Run("edit", func(t *testing.T) {
				edit := draft.Deployment
				edit.QuickParams = cloneAnyMap(edit.QuickParams)
				edit.QuickParams[tc.key] = tc.value
				for _, dryRun := range []bool{true, false} {
					status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
					refusal := decodeRefusal(t, body)
					if status != http.StatusBadRequest || refusal.Code != ErrorRequestFieldMisplaced || refusal.Params["field"] != field || refusal.Params["use"] != tc.use {
						t.Fatalf("edit dry_run=%v = %d %s, want %s on %s using %s", dryRun, status, body, ErrorRequestFieldMisplaced, field, tc.use)
					}
				}
			})
		})
	}
	after, _ := getDraft(t, h, dep.ID)
	if after.Revision != draft.Revision {
		t.Fatal("a refused edit changed the deployment")
	}
}

func TestEditYieldPolicyPointsToDedicatedRoute(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	draft, _ := getDraft(t, h, dep.ID)
	edit := draft.Deployment
	edit.YieldPolicy = &dto.YieldPolicyRequest{Policy: "anytime"}
	const use = "PUT /api/v1/deployments/{id}/yield-policy"
	for _, dryRun := range []bool{true, false} {
		status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
		refusal := decodeRefusal(t, body)
		if status != http.StatusBadRequest || refusal.Code != ErrorRequestFieldMisplaced || refusal.Params["field"] != "deployment.yield_policy" || refusal.Params["use"] != use {
			t.Errorf("edit dry_run=%v = %d %s, want %s on deployment.yield_policy", dryRun, status, body, ErrorRequestFieldMisplaced)
		}
	}
	previewRequest, err := json.Marshal(dto.EvaluateRequest{DeployRequest: edit, DeploymentID: dep.ID})
	if err != nil {
		t.Fatal(err)
	}
	status, preview := evaluateForFieldErrors(t, h, string(previewRequest))
	errors := fieldErrorsOf(t, preview)
	if status != http.StatusOK || string(preview["ok"]) != "false" || len(errors) != 1 ||
		errors[0].Field != "yield_policy" || errors[0].Code != ErrorRequestFieldMisplaced || errors[0].Params["use"] != use {
		t.Errorf("edit preview = %d ok=%s errors=%+v", status, preview["ok"], errors)
	}
	after, _ := getDraft(t, h, dep.ID)
	if after.Revision != draft.Revision {
		t.Fatal("a refused yield policy edit changed the deployment")
	}
}

func TestLegacySleepQuickParamsDraftRoundTripsUnchanged(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	row, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	var quick map[string]any
	if err := json.Unmarshal([]byte(row.QuickParams), &quick); err != nil {
		t.Fatal(err)
	}
	quick["sleepable"] = true
	quick["env_unset"] = []string{"HF_HUB_OFFLINE"}
	legacy, err := json.Marshal(quick)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("quick_params", string(legacy)).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	for _, key := range []string{"sleepable", "env_unset"} {
		if _, stated := draft.Deployment.QuickParams[key]; stated {
			t.Fatalf("draft unexpectedly states legacy quick_params.%s", key)
		}
	}
	if draft.Deployment.Sleepable {
		t.Fatal("the legacy key changed the top-level sleep setting")
	}
	edit := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}
	status, body := putEdit(t, h, dep.ID, edit, true)
	if status != http.StatusOK || len(decodePlan(t, body).Changes) != 0 {
		t.Fatalf("unchanged dry run = %d %s", status, body)
	}
	status, body = putEdit(t, h, dep.ID, edit, false)
	if status != http.StatusOK || len(decodeEditResult(t, body).Plan.Changes) != 0 {
		t.Fatalf("unchanged edit = %d %s", status, body)
	}
	after, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.QuickParams != string(legacy) || after.Sleepable || after.RestartRequestedAt != nil {
		t.Fatalf("unchanged edit stored quick_params=%s sleepable=%v restart=%v", after.QuickParams, after.Sleepable, after.RestartRequestedAt)
	}

	edit.Deployment.QuickParamsUnset = []string{"sleepable"}
	status, body = putEdit(t, h, dep.ID, edit, false)
	if status != http.StatusOK {
		t.Fatalf("explicit legacy unset = %d %s", status, body)
	}
	after, err = st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cleaned map[string]json.RawMessage
	if err := json.Unmarshal([]byte(after.QuickParams), &cleaned); err != nil {
		t.Fatal(err)
	}
	if _, exists := cleaned["sleepable"]; exists || string(cleaned["env_unset"]) != `["HF_HUB_OFFLINE"]` {
		t.Fatalf("explicit unset stored unexpected quick_params: %s", after.QuickParams)
	}
}

// TestEditPDDeploymentCanClearStoredPriorityScheduling verifies an edit can
// clear a legacy stored priority_scheduling flag on a PD deployment.
func TestEditPDDeploymentCanClearStoredPriorityScheduling(t *testing.T) {
	h, modelID, st := pdAPIFixture(t)
	create := httptest.NewRecorder()
	h.createDeployment(create, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(pdBody(modelID, pdOneEach, "")))))
	var dep dto.Deployment
	if err := json.Unmarshal(create.Body.Bytes(), &dep); create.Code != http.StatusCreated || err != nil {
		t.Fatalf("create PD = %d %s, decode=%v, want 201", create.Code, create.Body, err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("priority_scheduling", true).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	off := false
	draft.Deployment.PriorityScheduling = &off
	status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: "none"}, false)
	if status != http.StatusOK || decodeEditResult(t, body).Deployment.PriorityScheduling {
		t.Fatalf("clearing legacy PD priority = %d %s, want 200 with priority_scheduling=false", status, body)
	}
	row, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.PriorityScheduling {
		t.Fatal("the edit kept the legacy PD priority setting")
	}
}

// TestUndeclaredQuickParamsKeysAreRefusedAcrossWrites verifies that request-level
// fields, retired keys, and arbitrary invented keys placed inside quick_params
// are refused with REQUEST_FIELD_UNKNOWN across create, evaluate, and edit.
func TestUndeclaredQuickParamsKeysAreRefusedAcrossWrites(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	dep := editableDeployment(t, h, modelID)
	draft, _ := getDraft(t, h, dep.ID)

	for _, tc := range []struct {
		key   string
		value any
	}{
		{key: "yield_policy", value: map[string]any{"policy": "anytime"}},
		{key: "priority_scheduling", value: true},
		{key: "replicas", value: 2},
		{key: "vram_limit_gib", value: 8},
		{key: "image", value: "example/vllm:other"},
		{key: "extra_args", value: "--foo"},
		{key: "env", value: map[string]any{"FOO": "bar"}},
		{key: "sleep_level", value: 1},
		{key: "wake_on_request", value: true},
		{key: "invented_param", value: "x"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			field := "quick_params." + tc.key
			quick, err := json.Marshal(map[string]any{tc.key: tc.value})
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"name":"undeclared-qp","served_name":"undeclared-qp","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":%s}`, modelID, quick)
			t.Run("create", func(t *testing.T) {
				rec := httptest.NewRecorder()
				h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
				refusal := decodeRefusal(t, rec.Body.String())
				if rec.Code != http.StatusBadRequest || refusal.Code != ErrorRequestFieldUnknown || refusal.Params["field"] != field {
					t.Fatalf("create = %d %s, want 400 %s on %s", rec.Code, rec.Body, ErrorRequestFieldUnknown, field)
				}
			})
			t.Run("evaluate", func(t *testing.T) {
				status, preview := evaluateForFieldErrors(t, h, body)
				errs := fieldErrorsOf(t, preview)
				if status != http.StatusOK || string(preview["ok"]) != "false" || len(errs) != 1 ||
					errs[0].Field != field || errs[0].Code != ErrorRequestFieldUnknown {
					t.Fatalf("evaluate = %d ok=%s errors=%+v, want %s on %s", status, preview["ok"], errs, ErrorRequestFieldUnknown, field)
				}
			})
			t.Run("edit", func(t *testing.T) {
				edit := draft.Deployment
				edit.QuickParams = cloneAnyMap(edit.QuickParams)
				edit.QuickParams[tc.key] = tc.value
				wantField := "deployment." + field
				for _, dryRun := range []bool{true, false} {
					status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
					refusal := decodeRefusal(t, body)
					if status != http.StatusBadRequest || refusal.Code != ErrorRequestFieldUnknown || refusal.Params["field"] != wantField {
						t.Fatalf("edit dry_run=%v = %d %s, want 400 %s on %s", dryRun, status, body, ErrorRequestFieldUnknown, wantField)
					}
				}
			})
		})
	}
}
