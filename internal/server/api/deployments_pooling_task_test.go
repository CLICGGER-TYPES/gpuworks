package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// go test ./internal/server/api -run TestRawPoolingDeploymentMaterializesTask -count=1
func TestRawPoolingDeploymentMaterializesTask(t *testing.T) {
	for _, tc := range []struct{ operation, version, flag, value string }{
		{"openai.rerank", "0.23.0", "--runner", "pooling"},
		{"openai.rerank", "0.28.1.dev29", "--runner", "pooling"},
		{"openai.embeddings", "0.10.1.1", "--runner", "pooling"},
		{"openai.embeddings", "0.30.0", "--runner", "pooling"},
		{"openai.embeddings,openai.rerank", "0.23.0", "--runner", "pooling"},
		{"openai.rerank", "0.9.0", "--task", "score"},
		{"openai.embeddings", "0.9.0", "--task", "embed"},
	} {
		t.Run(tc.operation+"/"+tc.version, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "raw_pooling_task"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			var operations []map[string]string
			for _, operation := range strings.Split(tc.operation, ",") {
				operations = append(operations, map[string]string{"type": operation})
			}
			encodedOperations, _ := json.Marshal(operations)
			model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "fixture/opaque-model", Revision: "main", Name: "opaque-model", WeightBytes: 1 << 30, Operations: string(encodedOperations)})
			if err != nil {
				t.Fatal(err)
			}
			launchConfigNode(t, st, "pooling-node")
			h := &apiHandlers{d: Deps{Store: st}}
			body := fmt.Sprintf(`{"name":"raw-pooling","model_id":%d,"node_uuid":"pooling-node","engine":"vllm","image":"vllm/vllm-openai:v%s","quick_params":{"max_model_len":512}}`, model.ID, tc.version)
			previewResponse := httptest.NewRecorder()
			h.evaluate(previewResponse, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			if previewResponse.Code != http.StatusOK {
				t.Fatalf("evaluate=%d: %s", previewResponse.Code, previewResponse.Body.String())
			}
			var preview dto.EvaluateResponse
			if err := json.Unmarshal(previewResponse.Body.Bytes(), &preview); err != nil {
				t.Fatal(err)
			}
			if !preview.OK {
				t.Fatalf("preview not OK: %s", previewResponse.Body.String())
			}
			argv := append(append([]string(nil), preview.Entrypoint...), preview.Argv...)
			if got, ok := flagValue(argv, tc.flag); !ok || got != tc.value {
				t.Errorf("pooling preview lost task intent: %v", argv)
			}
			if got := preview.FormValues["extra_args"]; got != "" {
				t.Errorf("task default appeared in the custom arguments field: %q", got)
			}
			response := httptest.NewRecorder()
			h.createDeployment(response, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			if response.Code != http.StatusCreated {
				t.Fatalf("create=%d: %s", response.Code, response.Body.String())
			}
			var created dto.Deployment
			if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			stored, err := st.GetDeployment(created.ID)
			if err != nil {
				t.Fatal(err)
			}
			// New task defaults must survive the persisted launch, rather
			// than being added only to the preview and lost before agent execution.
			if !strings.Contains(stored.ExtraArgs, tc.flag+" "+tc.value) {
				t.Errorf("stored launch lost task intent: %s", stored.ExtraArgs)
			}
		})
	}
}

// The form sends the previous preview's extra_args back when the deployer
// changes images. A task chosen for one image must not pin the next one's task.
func TestPoolingDefaultsStayOutOfCustomArgsOnImageChange(t *testing.T) {
	h, id := engineArgsFixture(t)
	if _, err := h.d.Store.SetModelInferenceConfig(id, `[{"type":"openai.embeddings"}]`, ""); err != nil {
		t.Fatal(err)
	}
	preview := func(fields map[string]any) dto.EvaluateResponse {
		t.Helper()
		rec := engineArgsRequest(t, h, id, false, fields)
		var out dto.EvaluateResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || !out.OK {
			t.Fatalf("evaluate %s = %d %s", fields["image"], rec.Code, rec.Body)
		}
		return out
	}

	const modern = "vllm/vllm-openai:v0.30.0"
	first := preview(map[string]any{"engine": "vllm", "image": modern, "extra_args": "--dtype float16 --revision main"})
	if value, _ := flagValue(first.Argv, "--runner"); value != "pooling" || first.FormValues["dtype"] != "float16" {
		t.Fatalf("initial launch = %v, fields = %v", first.Argv, first.FormValues)
	}
	extra := first.FormValues["extra_args"]
	if extra != "--revision main" {
		t.Errorf("custom arguments after moving dtype = %q", extra)
	}

	legacy := preview(map[string]any{"engine": "vllm", "image": "vllm/vllm-openai:v0.9.0", "extra_args": extra})
	if value, _ := flagValue(legacy.Argv, "--task"); value != "embed" || countFlag(legacy.Argv, "--runner") != 0 || legacy.FormValues["extra_args"] != "--revision main" {
		t.Errorf("older image launch = %v, fields = %v", legacy.Argv, legacy.FormValues)
	}

	explicit := preview(map[string]any{"engine": "vllm", "image": modern, "extra_args": "--runner pooling"})
	if explicit.FormValues["extra_args"] != "--runner pooling" || countFlag(explicit.Argv, "--runner") != 1 {
		t.Errorf("explicit runner lost or duplicated: %v, fields = %v", explicit.Argv, explicit.FormValues)
	}

	// On an engine change the form keeps the user's choices, including
	// dtype moved from extra_args, and drops the old engine's defaults.
	fields := map[string]any{
		"engine": "sglang", "image": "lmsysorg/sglang:v0.5.21", "extra_args": extra,
		"quick_params": map[string]any{"dtype": first.FormValues["dtype"]},
	}
	next := preview(fields)
	cmd := append(next.Entrypoint, next.Argv...)
	if value, _ := flagValue(cmd, "--revision"); value != "main" || countFlag(cmd, "--runner") != 0 {
		t.Errorf("SGLang inherited the wrong arguments: %v", cmd)
	}
	if got := next.FormValues["gpu_memory_utilization"]; got != 0.88 {
		t.Fatalf("SGLang memory utilization = %v, want 0.88", got)
	}

	// Creation confirms all the parameters displayed by the SGLang preview.
	quick := make(map[string]any, len(next.EffectiveParams))
	for key := range next.EffectiveParams {
		quick[key] = next.FormValues[key]
	}
	fields["quick_params"] = quick
	fields["extra_args"] = next.FormValues["extra_args"]
	created := engineArgsRequest(t, h, id, true, fields)
	var dep dto.Deployment
	if created.Code != http.StatusCreated || json.Unmarshal(created.Body.Bytes(), &dep) != nil {
		t.Fatalf("create after switching to SGLang = %d %s", created.Code, created.Body)
	}
	if dep.ExtraArgs != "--revision main" || dep.QuickParams["dtype"] != "float16" || !reflect.DeepEqual(dep.QuickParams, quick) {
		t.Errorf("created with extra_args = %q, quick_params = %v, displayed = %v", dep.ExtraArgs, dep.QuickParams, quick)
	}
}

func TestTemplatePoolingDefaultsAreStoredInCatalogLayer(t *testing.T) {
	st, h, id := templateOperationsFixture(t, "pooling_template_layer")
	created := createTemplateDeployment(t, h, map[string]any{"template_id": id, "template_spec_name": "embed", "node_uuid": "pooling_template_layer-node", "image": "vllm/vllm-openai:v0.23.0"})
	row, err := st.GetDeployment(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	var selection deploy.CatalogSelection
	if err := json.Unmarshal([]byte(row.CatalogSelectionSnapshot), &selection); err != nil {
		t.Fatal(err)
	}
	if got, ok := flagValue(selection.ExtraArgs, "--runner"); !ok || got != "pooling" {
		t.Fatalf("template task not persisted: %v", selection.ExtraArgs)
	}
	if strings.Contains(row.ExtraArgs, "--runner") {
		t.Fatalf("template default attributed to user override: %q", row.ExtraArgs)
	}
}
