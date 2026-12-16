package deploy

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// Use the same A100/Qwen fixture as the startup budget tests with two ranks.
// The recording runtime checks the server's command, not NCCL execution.
func TestSGLangTimeoutPreviewAndScheduledLaunch(t *testing.T) {
	env := testenv.New(t)
	node := env.AddNode("sglang-timeout", testenv.WithGPUs(2, testenv.GPUSpec{
		Model: "A100", Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0", VRAMMB: 24576,
	}), testenv.WithDriverName("docker"))
	env.WaitNodeOnline(t, node.Name)
	nodes, err := env.Store().ListNodes()
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes=%d err=%v", len(nodes), err)
	}
	model, err := env.Store().UpsertModel(&store.Model{
		Source: "huggingface", SourceID: "fixture/sglang-timeout", Name: "sglang-timeout", Arch: "Qwen3ForCausalLM", WeightBytes: 1 << 30,
		Meta: `{"model_type":"qwen3","architectures":["Qwen3ForCausalLM"],"num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Store().UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: nodes[0].ID, State: proto.MFPresent, Path: testenv.ModelDir(t, "sglang-timeout")}); err != nil {
		t.Fatal(err)
	}
	const image = "fixture/sglang:stable"
	if _, err := env.Store().UpsertImage(&store.Image{Name: "sglang-timeout", ImageRef: image, EngineVersion: "0.5.23", Source: "custom", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	api := env.API(t)
	body, err := json.Marshal(map[string]any{
		"model_id": model.ID, "node_uuid": nodes[0].UUID, "engine": "sglang", "image": image, "served_name": "sglang-timeout",
		"placement": map[string]any{"tp": 2}, "quick_params": map[string]any{"max_model_len": 512},
	})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, status int, out any) {
		t.Helper()
		resp, err := api.PostJSON(path, body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s returned %d %s err=%v", path, resp.StatusCode, raw, err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}
	var preview dto.EvaluateResponse
	post("/api/v1/evaluate", http.StatusOK, &preview)
	if !preview.OK || preview.StartTimeoutSec != 1800 || !slices.Equal(preview.Command[max(0, len(preview.Command)-2):], []string{"--dist-timeout", "1800"}) {
		t.Fatalf("preview errors=%v timeout=%d command=%q", preview.Errors, preview.StartTimeoutSec, preview.Command)
	}
	var created dto.Deployment
	post("/api/v1/deployments", http.StatusCreated, &created)
	for _, params := range []map[string]any{preview.EffectiveParams, created.QuickParams} {
		if _, leaked := params[deploy.AutoTimeoutFlagsKey]; leaked {
			t.Fatalf("internal timeout marker in response: %v", params)
		}
	}
	instance := waitRunningInstance(t, env, nil)
	var desired proto.InstanceDesiredState
	if err := json.Unmarshal([]byte(instance.DesiredStateJSON), &desired); err != nil {
		t.Fatal(err)
	}
	actual, _ := withPreviewPort(slices.Concat(desired.Entrypoint, desired.Argv))
	if desired.StartTimeoutSeconds != preview.StartTimeoutSec || !slices.Equal(actual, preview.Command) {
		t.Fatalf("scheduled timeout=%d command=%q, preview=%q", desired.StartTimeoutSeconds, actual, preview.Command)
	}
}
