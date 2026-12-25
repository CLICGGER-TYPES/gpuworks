package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// GWKS-1102: a quick_params key nothing reads - a misspelt one, or an engine
// flag the parameter dictionary does not carry - was accepted by evaluate,
// create and edit and then dropped, so the deployment ran without it and the
// draft no longer showed it. Each now answers REQUEST_FIELD_UNKNOWN with the
// key's path, as quick_params_unset and the top level of the body already
// did, and nothing is stored.
func TestAQuickParamsKeyNothingReadsIsRefusedWithItsPath(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	for _, key := range []string{"block_size", "totally_bogus_key"} {
		body := fmt.Sprintf(`{"name":"unknown-key","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":{"max_model_len":2048,%q:16}}`, modelID, key)
		field := "quick_params." + key
		t.Run("create "+key, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			refusal := decodeRefusal(t, rec.Body.String())
			if rec.Code != http.StatusBadRequest || refusal.Code != ErrorRequestFieldUnknown || refusal.Params["field"] != field {
				t.Fatalf("create = %d %s, want 400 %s on %s", rec.Code, rec.Body, ErrorRequestFieldUnknown, field)
			}
			if deps, err := st.ListDeployments(); err != nil || len(deps) != 0 {
				t.Fatalf("a refused create left deployments: %v %v", deps, err)
			}
		})
		t.Run("evaluate "+key, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var preview dto.EvaluateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, fieldErr := range preview.Errors {
				if fieldErr.Field == field && fieldErr.Code == ErrorRequestFieldUnknown && fieldErr.Params["field"] == field {
					found = true
				}
			}
			if rec.Code != http.StatusOK || preview.OK || !found {
				t.Fatalf("evaluate = %d %s, want a %s field error on %s", rec.Code, rec.Body, ErrorRequestFieldUnknown, field)
			}
		})
	}

	dep := editableDeployment(t, h, modelID)
	draft, _ := getDraft(t, h, dep.ID)
	edit := draft.Deployment
	edit.QuickParams = cloneAnyMap(edit.QuickParams)
	edit.QuickParams["swap_space_gib"] = 4
	for _, dryRun := range []bool{true, false} {
		status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
		refusal := decodeRefusal(t, body)
		// An edit holds the deployment under "deployment": the path is the
		// key's place in the request body (ADR 0114 decision 2).
		if status != http.StatusBadRequest || refusal.Code != ErrorRequestFieldUnknown || refusal.Params["field"] != "deployment.quick_params.swap_space_gib" {
			t.Fatalf("edit (dry run %v) = %d %s, want 400 %s", dryRun, status, body, ErrorRequestFieldUnknown)
		}
	}
	if row, _ := st.GetDeployment(dep.ID); strings.Contains(row.QuickParams, "swap_space_gib") {
		t.Fatalf("a refused edit was stored: %s", row.QuickParams)
	}

	// A row that still holds such a key (the startup normalization drops
	// them, so only a row written past it does) opens and saves: its draft
	// states only what a request may, so the draft sent back is accepted.
	row, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored := strings.Replace(row.QuickParams, "{", `{"block_size":16,`, 1)
	if err := st.DB().Table("deployments").Where("id = ?", dep.ID).Update("quick_params", stored).Error; err != nil {
		t.Fatal(err)
	}
	old, raw := getDraft(t, h, dep.ID)
	if strings.Contains(raw, "block_size") {
		t.Fatalf("the draft states a key no request may: %s", raw)
	}
	if status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: old.Deployment, BaseRevision: old.Revision}, false); status != http.StatusOK {
		t.Fatalf("an old row's draft sent back = %d %s", status, body)
	}
	if row, _ := st.GetDeployment(dep.ID); strings.Contains(row.QuickParams, "block_size") {
		t.Fatalf("the saved row still holds the key: %s", row.QuickParams)
	}
}

// A clone is a create from the source's draft. A source row that still holds
// a key nothing reads clones cleanly: its draft does not state the key, so
// the create is accepted and the copy does not carry it. A clone that adds
// such a key is refused like any create, with the create's path.
func TestACloneOfARowHoldingAnUnreadQuickParamsKeyLeavesItBehind(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	row, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored := strings.Replace(row.QuickParams, "{", `{"block_size":16,`, 1)
	if err := st.DB().Table("deployments").Where("id = ?", dep.ID).Update("quick_params", stored).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	clone := draft.Deployment
	clone.Name, clone.ServedName = "edited-clone", "edited-clone"
	create := func(req dto.DeployRequest) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(jsonStr(req)))))
		return rec
	}
	rec := create(clone)
	if rec.Code != http.StatusCreated {
		t.Fatalf("clone of a row holding block_size = %d %s", rec.Code, rec.Body)
	}
	var copied dto.Deployment
	if err := json.Unmarshal(rec.Body.Bytes(), &copied); err != nil {
		t.Fatal(err)
	}
	copy, err := st.GetDeployment(copied.ID)
	if err != nil || strings.Contains(copy.QuickParams, "block_size") {
		t.Fatalf("the clone carries the key: %s (%v)", copy.QuickParams, err)
	}
	if source, _ := st.GetDeployment(dep.ID); !strings.Contains(source.QuickParams, "block_size") {
		t.Fatalf("cloning rewrote the source row: %s", source.QuickParams)
	}

	adding := draft.Deployment
	adding.Name, adding.ServedName = "edited-clone-2", "edited-clone-2"
	adding.QuickParams = cloneAnyMap(adding.QuickParams)
	adding.QuickParams["block_size"] = 16
	rec = create(adding)
	refusal := decodeRefusal(t, rec.Body.String())
	if rec.Code != http.StatusBadRequest || refusal.Code != ErrorRequestFieldUnknown || refusal.Params["field"] != "quick_params.block_size" {
		t.Fatalf("clone that states block_size = %d %s, want 400 %s", rec.Code, rec.Body, ErrorRequestFieldUnknown)
	}
	if n := deploymentCount(t, st); n != 2 {
		t.Fatalf("deployments = %d, want the source and one clone", n)
	}
}
