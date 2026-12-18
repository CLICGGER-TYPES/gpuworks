package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Reproduces GWKS-1126 end-to-end across draft, evaluate, create, edit dry-run,
// and edit save: when extra_args carries --speculative-config, both draft and
// evaluate expose composite_flag_params, and explicitly setting speculative_*
// quick_params alongside --speculative-config is rejected with
// LAUNCH_CONFIG_CONFLICT instead of silently discarding the form values.
func TestSpeculativeCompositeFlagConflictAcrossCreateEvaluateAndEdit(t *testing.T) {
	const specJSON = `{"method":"mtp","num_speculative_tokens":3}`
	const extraArgs = "--block-size 1024 --speculative-config '" + specJSON + "'"

	h, modelID := engineArgsFixture(t)
	dep := createTemplateDeployment(t, h, map[string]any{
		"name":       "gwks-1126-mtp",
		"model_id":   modelID,
		"node_uuid":  "engine-args-node",
		"engine":     "vllm",
		"image":      "vllm/vllm-openai:latest",
		"extra_args": extraArgs,
	})

	// 1. Draft exposes composite_flag_params on the wire with all three keys.
	draft, rawDraft := getDraft(t, h, dep.ID)
	var draftWire map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawDraft), &draftWire); err != nil {
		t.Fatal(err)
	}
	wantComposite := []deploy.CompositeFlagParam{
		{Key: "speculative_algorithm", Flag: "--speculative-config", Value: specJSON, Source: "extra_args"},
		{Key: "speculative_draft_model", Flag: "--speculative-config", Value: specJSON, Source: "extra_args"},
		{Key: "speculative_tokens", Flag: "--speculative-config", Value: specJSON, Source: "extra_args"},
	}
	if string(draftWire["composite_flag_params"]) != jsonStr(wantComposite) {
		t.Fatalf("draft composite_flag_params = %s, want %s", draftWire["composite_flag_params"], jsonStr(wantComposite))
	}

	// 2. Unchanged edit preview succeeds and reports the same composite_flag_params.
	rec := postJSON(t, h.evaluate, "/api/v1/evaluate", jsonStr(dto.EvaluateRequest{
		DeployRequest: draft.Deployment,
		DeploymentID:  dep.ID,
	}), nil)
	var okPreview dto.EvaluateResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &okPreview) != nil || !okPreview.OK {
		t.Fatalf("unchanged edit evaluate = %d %s", rec.Code, rec.Body)
	}
	if jsonStr(okPreview.CompositeFlagParams) != jsonStr(wantComposite) {
		t.Fatalf("evaluate composite_flag_params = %s, want %s", jsonStr(okPreview.CompositeFlagParams), jsonStr(wantComposite))
	}

	// 3. Edit with form speculative_algorithm=mtp & speculative_tokens=5 while
	// keeping --speculative-config in extra_args (matching realistic frontend
	// edit payload with untouched keys in quick_params_unset).
	conflictReq := draft.Deployment
	conflictReq.QuickParams = maps.Clone(draft.Deployment.QuickParams)
	conflictReq.QuickParams["speculative_algorithm"] = "mtp"
	conflictReq.QuickParams["speculative_tokens"] = 5
	conflictReq.QuickParamsUnset = []string{"enable_prefix_caching", "max_num_seqs"}

	rec = postJSON(t, h.evaluate, "/api/v1/evaluate", jsonStr(dto.EvaluateRequest{
		DeployRequest: conflictReq,
		DeploymentID:  dep.ID,
	}), nil)
	var badPreview dto.EvaluateResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &badPreview) != nil {
		t.Fatalf("conflict edit evaluate = %d %s", rec.Code, rec.Body)
	}
	if badPreview.OK || len(badPreview.Errors) != 1 {
		t.Fatalf("conflict edit evaluate = ok:%v errors:%+v, want 1 field error", badPreview.OK, badPreview.Errors)
	}
	if jsonStr(badPreview.CompositeFlagParams) != jsonStr(wantComposite) {
		t.Fatalf("conflict edit evaluate lost composite_flag_params: %s", jsonStr(badPreview.CompositeFlagParams))
	}
	fieldErr := badPreview.Errors[0]
	if fieldErr.Field != "speculative_algorithm" || fieldErr.Code != ErrorLaunchConfigConflict ||
		fieldErr.Params["key"] != "speculative_algorithm" || fieldErr.Params["flag"] != "--speculative-config" ||
		fieldErr.Params["field_value"] != "mtp" || fieldErr.Params["extra_value"] != specJSON {
		t.Fatalf("unexpected field error: %+v", fieldErr)
	}

	editBody := dto.DeploymentEditRequest{Deployment: conflictReq, BaseRevision: draft.Revision}
	for _, dryRun := range []bool{true, false} {
		status, body := putEdit(t, h, dep.ID, editBody, dryRun)
		if status != http.StatusBadRequest {
			t.Fatalf("putEdit(dryRun=%v) status = %d %s, want 400", dryRun, status, body)
		}
		var errResp struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal([]byte(body), &errResp); err != nil {
			t.Fatalf("decode error body %s: %v", body, err)
		}
		if errResp.Code != ErrorLaunchConfigConflict || errResp.Params["key"] != "speculative_algorithm" ||
			errResp.Params["flag"] != "--speculative-config" || errResp.Params["field_value"] != "mtp" ||
			errResp.Params["extra_value"] != specJSON {
			t.Fatalf("putEdit(dryRun=%v) error = %+v", dryRun, errResp)
		}
	}

	// 4. Create path with realistic frontend default payload + conflicting
	// speculative fields and --speculative-config in extra_args.
	createConflict := map[string]any{
		"name":       "gwks-1126-create-conflict",
		"model_id":   modelID,
		"node_uuid":  "engine-args-node",
		"engine":     "vllm",
		"image":      "vllm/vllm-openai:latest",
		"extra_args": extraArgs,
		"quick_params": map[string]any{
			"dtype":                  "auto",
			"gpu_memory_utilization": 0.9,
			"speculative_algorithm":  "mtp",
			"speculative_tokens":     5,
		},
		"placement": map[string]any{"tp": 1},
	}
	evalCreateRec := postJSON(t, h.evaluate, "/api/v1/evaluate", jsonStr(createConflict), nil)
	var evalCreate dto.EvaluateResponse
	if evalCreateRec.Code != http.StatusOK || json.Unmarshal(evalCreateRec.Body.Bytes(), &evalCreate) != nil {
		t.Fatalf("create evaluate = %d %s", evalCreateRec.Code, evalCreateRec.Body)
	}
	if evalCreate.OK || len(evalCreate.Errors) != 1 || evalCreate.Errors[0].Code != ErrorLaunchConfigConflict || evalCreate.Errors[0].Field != "speculative_algorithm" {
		t.Fatalf("create evaluate = ok:%v errors:%+v", evalCreate.OK, evalCreate.Errors)
	}
	if jsonStr(evalCreate.CompositeFlagParams) != jsonStr(wantComposite) {
		t.Fatalf("create conflict evaluate lost composite_flag_params: %s", jsonStr(evalCreate.CompositeFlagParams))
	}
	createRec := httptest.NewRecorder()
	h.createDeployment(createRec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(jsonStr(createConflict)))))
	if createRec.Code != http.StatusBadRequest || !strings.Contains(createRec.Body.String(), ErrorLaunchConfigConflict) {
		t.Fatalf("create with conflict = %d %s, want 400 %s", createRec.Code, createRec.Body, ErrorLaunchConfigConflict)
	}

	// 5. Create evaluate with --speculative-config alone (no speculative quick_params)
	// succeeds and exposes composite_flag_params for the create form UI.
	createClean := map[string]any{
		"model_id":   modelID,
		"node_uuid":  "engine-args-node",
		"engine":     "vllm",
		"image":      "vllm/vllm-openai:latest",
		"extra_args": extraArgs,
		"quick_params": map[string]any{
			"dtype":                  "auto",
			"gpu_memory_utilization": 0.9,
		},
		"placement": map[string]any{"tp": 1},
	}
	cleanRec := postJSON(t, h.evaluate, "/api/v1/evaluate", jsonStr(createClean), nil)
	var cleanEval dto.EvaluateResponse
	if cleanRec.Code != http.StatusOK || json.Unmarshal(cleanRec.Body.Bytes(), &cleanEval) != nil || !cleanEval.OK {
		t.Fatalf("clean create evaluate = %d %s", cleanRec.Code, cleanRec.Body)
	}
	if jsonStr(cleanEval.CompositeFlagParams) != jsonStr(wantComposite) {
		t.Fatalf("clean create composite_flag_params = %s, want %s", jsonStr(cleanEval.CompositeFlagParams), jsonStr(wantComposite))
	}
}

func TestDraftCompositeFlagParamsFromTemplateAndMalformedArgs(t *testing.T) {
	h, _ := engineArgsFixture(t)
	const templateSpec = `{"method":"dspark","num_speculative_tokens":7}`
	const templateSnapshot = `{"extra_args":["--speculative-config","{\"method\":\"dspark\",\"num_speculative_tokens\":7}"]}`

	// Malformed extra_args still opens and preserves template composite ownership.
	draft, err := h.deploymentDraft(&store.Deployment{
		Engine:                   "vllm",
		ExtraArgs:                "--speculative-config '",
		CatalogSelectionSnapshot: templateSnapshot,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []deploy.CompositeFlagParam{
		{Key: "speculative_algorithm", Flag: "--speculative-config", Value: templateSpec, Source: "template_args"},
		{Key: "speculative_draft_model", Flag: "--speculative-config", Value: templateSpec, Source: "template_args"},
		{Key: "speculative_tokens", Flag: "--speculative-config", Value: templateSpec, Source: "template_args"},
	}
	if jsonStr(draft.CompositeFlagParams) != jsonStr(want) {
		t.Fatalf("draft composite_flag_params = %s, want %s", jsonStr(draft.CompositeFlagParams), jsonStr(want))
	}
}

// A deployment configured via form speculative_* fields can migrate to a custom
// --speculative-config in extra_args in a single edit by unsetting the stored
// form keys, without tripping LAUNCH_CONFIG_UNSET_CONFLICT.
func TestSingleEditMigrationFromQuickParamsToCompositeExtraArgs(t *testing.T) {
	const customSpec = `{"method":"mtp","num_speculative_tokens":5,"enforce_eager":true}`
	h, modelID := engineArgsFixture(t)
	dep := createTemplateDeployment(t, h, map[string]any{
		"name":      "gwks-1126-migrate",
		"model_id":  modelID,
		"node_uuid": "engine-args-node",
		"engine":    "vllm",
		"image":     "vllm/vllm-openai:latest",
		"quick_params": map[string]any{
			"speculative_algorithm": "mtp",
			"speculative_tokens":    3,
		},
	})
	draft, _ := getDraft(t, h, dep.ID)

	migrate := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}
	migrate.Deployment.QuickParams = maps.Clone(draft.Deployment.QuickParams)
	delete(migrate.Deployment.QuickParams, "speculative_algorithm")
	delete(migrate.Deployment.QuickParams, "speculative_tokens")
	migrate.Deployment.QuickParamsUnset = []string{"speculative_algorithm", "speculative_tokens"}
	migrate.Deployment.ExtraArgs = "--speculative-config '" + customSpec + "'"

	preview := previewDraftArgs(t, h, dep.ID, migrate.Deployment)
	if got, _ := flagValue(preview, "--speculative-config"); got != customSpec || countFlag(preview, "--speculative-config") != 1 {
		t.Fatalf("migrated preview --speculative-config = %q, argv = %v", got, preview)
	}
	if status, body := putEdit(t, h, dep.ID, migrate, true); status != http.StatusOK {
		t.Fatalf("migration dry run = %d %s", status, body)
	}
	if status, body := putEdit(t, h, dep.ID, migrate, false); status != http.StatusOK {
		t.Fatalf("migration save = %d %s", status, body)
	}
	reopened, _ := getDraft(t, h, dep.ID)
	if _, still := reopened.Deployment.QuickParams["speculative_algorithm"]; still {
		t.Fatalf("old speculative_algorithm survived migration: %v", reopened.Deployment.QuickParams)
	}
	if len(reopened.CompositeFlagParams) != 3 || reopened.CompositeFlagParams[0].Value != customSpec {
		t.Fatalf("reopened composite_flag_params = %#v", reopened.CompositeFlagParams)
	}
}

func TestTemplateCompositeFlagConflictRejectedOnEvaluateAndCreate(t *testing.T) {
	const templateSpec = `{"method":"dspark","num_speculative_tokens":7,"draft_sample_method":"probabilistic"}`
	h, modelID := engineArgsFixture(t)
	argsJSON, err := json.Marshal([]string{"--speculative-config", templateSpec})
	if err != nil {
		t.Fatal(err)
	}
	fixture := store.InferenceModel{
		ModelID: "acme/template-spec-conflict", DisplayTitle: "Template Spec Conflict", Source: "upstream", Architecture: "llama", ContextLength: 8192,
		Specs: []store.InferenceSpecRow{{
			Name: "dspark-spec", Scenario: "balanced", Engine: "vllm", Image: "vllm/vllm-openai:latest", Quantization: "bf16", WeightBytes: 4 << 30,
			WeightSources: `[{"provider":"huggingface","repo_id":"org/engine-args"}]`,
			GPUs:          `{"vendor":"nvidia"}`, Args: string(argsJSON),
		}},
	}
	if err := h.d.Store.ReconcileInferenceCatalog([]store.InferenceModel{fixture}); err != nil {
		t.Fatal(err)
	}
	template, err := h.d.Store.InferenceModelByModelID(fixture.ModelID)
	if err != nil {
		t.Fatal(err)
	}

	reqBody := jsonStr(map[string]any{
		"name":                 "gwks-1126-tpl-conflict",
		"model_id":             modelID,
		"template_id":          template.ID,
		"template_spec_source": "upstream",
		"template_spec_name":   "dspark-spec",
		"node_uuid":            "engine-args-node",
		"engine":               "vllm",
		"quick_params": map[string]any{
			"speculative_algorithm": "mtp",
			"speculative_tokens":    5,
		},
		"placement": map[string]any{"tp": 1},
	})
	evalRec := postJSON(t, h.evaluate, "/api/v1/evaluate", reqBody, nil)
	var evaluated dto.EvaluateResponse
	if evalRec.Code != http.StatusOK || json.Unmarshal(evalRec.Body.Bytes(), &evaluated) != nil {
		t.Fatalf("template conflict evaluate = %d %s", evalRec.Code, evalRec.Body)
	}
	if evaluated.OK || len(evaluated.Errors) != 1 || evaluated.Errors[0].Code != ErrorLaunchConfigTemplateConflict || evaluated.Errors[0].Field != "speculative_algorithm" {
		t.Fatalf("template conflict evaluate = ok:%v errors:%+v", evaluated.OK, evaluated.Errors)
	}
	if len(evaluated.CompositeFlagParams) != 3 || evaluated.CompositeFlagParams[0].Source != "template_args" || evaluated.CompositeFlagParams[0].Value != templateSpec {
		t.Fatalf("template conflict composite_flag_params = %#v", evaluated.CompositeFlagParams)
	}
	createRec := httptest.NewRecorder()
	h.createDeployment(createRec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(reqBody))))
	if createRec.Code != http.StatusBadRequest || !strings.Contains(createRec.Body.String(), ErrorLaunchConfigTemplateConflict) {
		t.Fatalf("template conflict create = %d %s, want 400 %s", createRec.Code, createRec.Body, ErrorLaunchConfigTemplateConflict)
	}
}
