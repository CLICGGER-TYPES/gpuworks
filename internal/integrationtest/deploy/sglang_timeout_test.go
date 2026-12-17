package deploy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// The two-rank version of the A100/Qwen fixture in template_export_startup_test.go.
// The recording runtime checks the server's command, not NCCL execution.
func TestSGLangTimeoutPreviewAndScheduledLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, image, version string
		limit                int
	}{
		{"catalog version removed", "fixture/sglang:stable", "0.5.23", 0},
		{"catalog version added", "fixture/sglang:stable", "", 0},
		{"deployment overrides template", "fixture/sglang:v0.5.23", "0.5.23", 7200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exerciseSGLangTimeout(t, tc.image, tc.version, tc.limit)
		})
	}
}

func exerciseSGLangTimeout(t *testing.T, image, version string, limit int) {
	t.Helper()
	env := testenv.New(t)
	node := env.AddNode("sglang-timeout", testenv.WithGPUs(2, testenv.GPUSpec{
		Model: "A100", Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0", VRAMMB: 24576,
	}), testenv.WithDriverName("docker"))
	env.WaitNodeOnline(t, node.Name)
	env.WaitNodeGPUs(t, node.Name, 2)
	storedNode, err := env.Store().NodeByUUID(node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	modelDir := testenv.ModelDir(t, "sglang-timeout")
	if err := env.Store().SetStorageNodePath(env.Store().DefaultLocalStorageID(), storedNode.ID, filepath.Dir(modelDir)); err != nil {
		t.Fatal(err)
	}
	const revision = "48d788eca847d4d7548f375ad03d3c9312f6139e"
	model, err := env.Store().UpsertModel(&store.Model{
		Source: "huggingface", SourceID: "fixture/sglang-timeout", Name: "sglang-timeout", Arch: "Qwen3ForCausalLM", WeightBytes: 1 << 30,
		Revision: revision, Precision: "bf16",
		Operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream"}]`,
		Meta:       `{"model_type":"qwen3","architectures":["Qwen3ForCausalLM"],"num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Store().UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: storedNode.ID, State: proto.MFPresent, Path: modelDir, Revision: revision, SizeBytes: model.WeightBytes}); err != nil {
		t.Fatal(err)
	}
	catalogVersion := func(v string) {
		t.Helper()
		if _, err := env.Store().UpsertImage(&store.Image{Name: "sglang-timeout", ImageRef: image, EngineVersion: v, Source: "custom", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	catalogVersion(version)
	request := map[string]any{
		"model_id": model.ID, "node_uuid": node.UUID, "engine": "sglang", "image": image, "served_name": "sglang-timeout",
		"placement": map[string]any{"tp": 2}, "quick_params": map[string]any{"max_model_len": 512},
	}
	budget := 1800
	if limit > 0 {
		// Export must replay the instance's 7200 seconds even though the
		// template layer still says 3600.
		if err := env.Store().ReconcileInferenceCatalog([]store.InferenceModel{{
			ModelID: model.SourceID, DisplayTitle: "Template budget", Source: "upstream", Architecture: "qwen3", ContextLength: 2048,
			Specs: []store.InferenceSpecRow{{Name: "long-first-start", Scenario: "balanced", Engine: "sglang", Image: image, Quantization: "bf16", WeightBytes: model.WeightBytes,
				WeightSources: `[{"provider":"huggingface","repo_id":"fixture/sglang-timeout","revision":"` + revision + `"}]`, GPUs: `{"vendor":"nvidia","cc":">=8.0"}`,
				APIContract: `{"operations":` + model.Operations + `}`, StartTimeoutSec: 3600}},
		}}); err != nil {
			t.Fatal(err)
		}
		template, err := env.Store().InferenceModelByModelID(model.SourceID)
		if err != nil {
			t.Fatal(err)
		}
		request["template_id"], request["template_spec_source"], request["template_spec_name"] = template.ID, "upstream", "long-first-start"
		request["start_timeout_sec"], budget = limit, limit
	}
	api := env.API(t)
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var preview dto.EvaluateResponse
	if err := json.Unmarshal(postAction(t, api, "/api/v1/evaluate", string(body), http.StatusOK), &preview); err != nil {
		t.Fatal(err)
	}
	if !preview.OK || preview.StartTimeoutSec != budget {
		t.Fatalf("preview errors=%v timeout=%d command=%q", preview.Errors, preview.StartTimeoutSec, preview.Command)
	}
	for _, flag := range []string{"--dist-timeout", "--watchdog-timeout"} {
		i := slices.Index(preview.Command, flag)
		if version == "" {
			if i >= 0 {
				t.Errorf("unknown version got %s", flag)
			}
		} else if i < 0 || i+1 >= len(preview.Command) || preview.Command[i+1] != strconv.Itoa(budget) {
			t.Errorf("want %s %d, got %q", flag, budget, preview.Command)
		}
	}
	var created dto.Deployment
	if err := json.Unmarshal(postAction(t, api, "/api/v1/deployments", string(body), http.StatusCreated), &created); err != nil {
		t.Fatal(err)
	}
	for _, params := range []map[string]any{preview.EffectiveParams, preview.FormValues, created.QuickParams} {
		if _, leaked := params[deploy.AutoTimeoutFlagsKey]; leaked {
			t.Fatalf("internal timeout marker in response: %v", params)
		}
	}
	checkCommand := func(instance store.Instance) {
		t.Helper()
		var desired proto.InstanceDesiredState
		if err := json.Unmarshal([]byte(instance.DesiredStateJSON), &desired); err != nil {
			t.Fatal(err)
		}
		actual, _ := withPreviewPort(slices.Concat(desired.Entrypoint, desired.Argv))
		if desired.StartTimeoutSeconds != budget || !slices.Equal(actual, preview.Command) {
			t.Errorf("scheduled timeout=%d command=%q, preview=%q", desired.StartTimeoutSeconds, actual, preview.Command)
		}
	}
	first := waitRunningInstance(t, env, nil)
	checkCommand(first)
	path := fmt.Sprintf("/api/v1/deployments/%d", created.ID)
	if limit == 0 {
		// No change to the deployment, its image reference or the startup budget.
		if version == "" {
			catalogVersion("0.5.23")
		} else {
			catalogVersion("")
		}
		postAction(t, api, path+"/restart", `{"strategy":"all"}`, http.StatusAccepted)
		checkCommand(waitRunningInstance(t, env, map[string]bool{first.UUID: true}))
	}
	var exported struct {
		Saveable bool `json:"saveable"`
	}
	data := postAction(t, api, path+"/catalog-template", "{}", http.StatusOK)
	if err := json.Unmarshal(data, &exported); err != nil || !exported.Saveable {
		t.Fatalf("export failed: %v, %s", err, data)
	}
}
