package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A service created with an opaque JSON flag in the custom arguments keeps
// the flag when the deployer edits an unrelated field, including on restart.
func TestDraftKeepsUserSpeculativeConfigThroughEditAndClone(t *testing.T) {
	const config = `{"method":"mtp","num_speculative_tokens":3}`
	const args = "--block-size 1024 --speculative-config '" + config + "'"
	h, model := engineArgsFixture(t)
	dep := createTemplateDeployment(t, h, map[string]any{
		"name": "custom-mtp", "model_id": model, "node_uuid": "engine-args-node",
		"engine": "vllm", "image": "vllm/vllm-openai:latest", "extra_args": args,
	})
	if err := h.d.Store.SetDeploymentState(dep.ID, store.DeployStopped); err != nil {
		t.Fatal(err)
	}
	draft, raw := getDraft(t, h, dep.ID)
	wire := decodeMap(t, []byte(raw))
	if got := jsonStr(wire["extra_arg_param_keys"]); got != `["speculative_algorithm","speculative_draft_model","speculative_tokens"]` {
		t.Fatalf("extra_arg_param_keys = %s", got)
	}
	if _, ok := wire["template_param_keys"]; ok {
		t.Fatal("user arguments were attributed to a template")
	}

	edit := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Start: true}
	edit.Deployment.QuickParams = maps.Clone(draft.Deployment.QuickParams)
	edit.Deployment.QuickParams["max_model_len"] = 4096
	preview := previewDraftArgs(t, h, dep.ID, edit.Deployment)
	for flag, want := range map[string]string{"--speculative-config": config, "--block-size": "1024"} {
		if got, _ := flagValue(preview, flag); got != want || countFlag(preview, flag) != 1 {
			t.Fatalf("preview %s = %q, want exactly one %q: %v", flag, got, want, preview)
		}
	}
	status, body := putEdit(t, h, dep.ID, edit, true)
	if status != http.StatusOK {
		t.Fatalf("dry run = %d %s", status, body)
	}
	if changes := decodePlan(t, body).Changes; len(changes) != 1 || changes[0].Field != "quick_params.max_model_len" {
		t.Fatalf("expected only the context length to change, got %+v", changes)
	}
	if status, body = putEdit(t, h, dep.ID, edit, false); status != http.StatusOK {
		t.Fatalf("save and start = %d %s", status, body)
	}
	row, err := h.d.Store.GetDeployment(dep.ID)
	if err != nil || row.State != store.DeployActive {
		t.Fatalf("save and start did not activate the deployment: %v", err)
	}
	saved, _ := getDraft(t, h, dep.ID)
	if saved.Deployment.ExtraArgs != draft.Deployment.ExtraArgs || saved.Deployment.QuickParams["max_model_len"] != float64(4096) {
		t.Fatalf("reopened draft: extra_args=%q quick_params=%v", saved.Deployment.ExtraArgs, saved.Deployment.QuickParams)
	}
	clone := saved.Deployment
	clone.Name, clone.ServedName = "custom-mtp-copy", "custom-mtp-copy"
	copied := createTemplateDeployment(t, h, decodeMap(t, []byte(jsonStr(clone))))
	copiedDraft, _ := getDraft(t, h, copied.ID)
	if copiedDraft.Deployment.ExtraArgs != draft.Deployment.ExtraArgs {
		t.Fatalf("clone changed custom arguments: %q", copiedDraft.Deployment.ExtraArgs)
	}

	edit = dto.DeploymentEditRequest{Deployment: saved.Deployment, BaseRevision: saved.Revision}
	const updated = `{"method":"mtp","num_speculative_tokens":5,"enforce_eager":true}`
	edit.Deployment.ExtraArgs = strings.Replace(edit.Deployment.ExtraArgs, config, updated, 1)
	if status, body = putEdit(t, h, dep.ID, edit, false); status != http.StatusOK {
		t.Fatalf("edit the custom JSON = %d %s", status, body)
	}
	updatedDraft, _ := getDraft(t, h, dep.ID)
	preview = previewDraftArgs(t, h, dep.ID, updatedDraft.Deployment)
	if got, _ := flagValue(preview, "--speculative-config"); got != updated || countFlag(preview, "--speculative-config") != 1 {
		t.Fatalf("updated custom JSON was lost or duplicated: %v", preview)
	}
	edit = dto.DeploymentEditRequest{Deployment: updatedDraft.Deployment, BaseRevision: updatedDraft.Revision}
	edit.Deployment.QuickParamsUnset = []string{"speculative_draft_model"}
	if status, body = putEdit(t, h, dep.ID, edit, false); status != http.StatusBadRequest || !strings.Contains(body, ErrorLaunchConfigUnsetConflict) || !strings.Contains(body, `"source":"extra_args"`) {
		t.Fatalf("explicit clear with the flag still present = %d %s", status, body)
	}
	edit.Deployment.ExtraArgs = "--block-size 1024"
	if status, body = putEdit(t, h, dep.ID, edit, false); status != http.StatusOK {
		t.Fatalf("remove the custom speculative flag = %d %s", status, body)
	}
	removed, raw := getDraft(t, h, dep.ID)
	if removed.Deployment.ExtraArgs != "--block-size 1024" || strings.Contains(raw, `"extra_arg_param_keys"`) {
		t.Fatalf("removed flag still appears in the draft: %s", raw)
	}
	preview = previewDraftArgs(t, h, dep.ID, removed.Deployment)
	if block, _ := flagValue(preview, "--block-size"); block != "1024" || countFlag(preview, "--speculative-config") != 0 {
		t.Fatalf("preview after removing speculative decoding: %v", preview)
	}
}

func previewDraftArgs(t *testing.T, h *apiHandlers, id uint, request dto.DeployRequest) []string {
	t.Helper()
	rec := postJSON(t, h.evaluate, "/api/v1/evaluate", jsonStr(dto.EvaluateRequest{DeployRequest: request, DeploymentID: id}), nil)
	var preview dto.EvaluateResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &preview) != nil || !preview.OK {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body)
	}
	return preview.Argv
}

// Stored text can predate the current parser. It must still open for correction.
func TestDraftReadsExtraArgKeysWithoutRewritingStoredText(t *testing.T) {
	h, _ := engineArgsFixture(t)
	const template = `{"extra_args":["--speculative-config","{\"method\":\"mtp\"}"]}`
	const keysJSON = `["speculative_algorithm","speculative_draft_model","speculative_tokens"]`
	for _, tc := range []struct {
		name, engine, args, snapshot, wantExtra, wantTemplate string
	}{
		{"inline and template", "vllm", `--speculative-config='{"method":"mtp"}'`, template, keysJSON, keysJSON},
		{"argv array", "vllm", `["--speculative-config","{\"method\":\"mtp\",\"vendor_option\":true}"]`, "", keysJSON, ""},
		{"template only", "vllm", "", template, "", keysJSON},
		{"single key and unknown flag", "vllm", "--max-model-len 8K --block-size 1024", "", "", ""},
		{"another engine", "sglang", "--speculative-algorithm EAGLE3", "", "", ""},
		{"malformed user text", "vllm", "--speculative-config '", template, "", keysJSON},
		{"unrecognized stored engine", "unregistered", "--upstream-option x", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft, err := h.deploymentDraft(&store.Deployment{Engine: tc.engine, ExtraArgs: tc.args, CatalogSelectionSnapshot: tc.snapshot}, nil)
			if err != nil || draft.Deployment.ExtraArgs != tc.args {
				t.Fatalf("draft extra_args=%q, error=%v", draft.Deployment.ExtraArgs, err)
			}
			var wire map[string]json.RawMessage
			if err := json.Unmarshal([]byte(jsonStr(draft)), &wire); err != nil {
				t.Fatal(err)
			}
			if got := string(wire["extra_arg_param_keys"]); got != tc.wantExtra {
				t.Fatalf("extra_arg_param_keys=%s, want %s", got, tc.wantExtra)
			}
			if got := string(wire["template_param_keys"]); got != tc.wantTemplate {
				t.Fatalf("template_param_keys=%s, want %s", got, tc.wantTemplate)
			}
		})
	}
}
