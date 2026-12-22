package modeldownload

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/testenv"
)

// A forced registration goes past every finding of the directory check but
// an empty directory and an unfinished download, and keeps the directory's
// real size.
func TestForceRegistrationThroughRealAgent(t *testing.T) {
	env := testenv.New(t)
	node := env.AddNode("forced-registration", testenv.WithDriverName("fake"))
	env.WaitNodeOnline(t, node.Name)
	api := env.API(t)
	post := func(t *testing.T, path string, force bool, status int) map[string]any {
		t.Helper()
		request := map[string]any{"node_uuid": node.UUID, "path": path}
		if force {
			request["force"] = true
		}
		body, _ := json.Marshal(request)
		response, err := api.PostJSON("/api/v1/models/local", body)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status {
			t.Fatalf("force=%v status=%d want=%d body=%s err=%v", force, response.StatusCode, status, raw, err)
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	write := func(t *testing.T, name string, files map[string]string) (string, int64) {
		t.Helper()
		// Local registrations take their default source ID from the directory name.
		dir, err := os.MkdirTemp(t.TempDir(), name+"-")
		if err != nil {
			t.Fatal(err)
		}
		var size int64
		for name, content := range files {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			size += int64(len(content))
		}
		return dir, size
	}
	unchanged := func(t *testing.T, dir string, files map[string]string) {
		t.Helper()
		for name, content := range files {
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || string(got) != content {
				t.Fatalf("file %s: got %q, want %q, err=%v", name, got, content, err)
			}
		}
	}

	remove := func(t *testing.T, id float64, dir string, status int) map[string]any {
		t.Helper()
		modelURL := fmt.Sprintf("/api/v1/models/%.0f", id)
		detailResponse, err := api.Get(modelURL)
		if err != nil {
			t.Fatal(err)
		}
		var detail struct {
			Nodes []struct {
				FileID   uint   `json:"file_id"`
				NodeUUID string `json:"node_uuid"`
				Path     string `json:"path"`
			} `json:"nodes"`
		}
		err = json.NewDecoder(detailResponse.Body).Decode(&detail)
		detailResponse.Body.Close()
		if err != nil || detailResponse.StatusCode != http.StatusOK || len(detail.Nodes) != 1 ||
			detail.Nodes[0].FileID == 0 || detail.Nodes[0].NodeUUID != node.UUID || detail.Nodes[0].Path != dir {
			t.Fatalf("registered parent: status=%d detail=%+v err=%v", detailResponse.StatusCode, detail, err)
		}
		file := detail.Nodes[0]
		response, err := api.Delete(fmt.Sprintf("%s/nodes/%s?file_id=%d&expected_path=%s", modelURL, file.NodeUUID, file.FileID, url.QueryEscape(file.Path)))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(response.Body).Decode(&body); err != nil || response.StatusCode != status {
			t.Fatalf("delete: status=%d want=%d body=%v err=%v", response.StatusCode, status, body, err)
		}
		return body
	}

	// GPUWorks has no contract for two component classes this pipeline uses.
	pipeline := map[string]string{
		"model_index.json":                                `{"_class_name":"QwenImagePipeline","scheduler":["diffusers","FlowMatchEulerDiscreteScheduler"],"transformer":["diffusers","QwenImageTransformer2DModel"],"vae":["diffusers","AutoencoderKLQwenImage"],"processor":["transformers","Qwen3VLProcessor"],"text_encoder":["transformers","Qwen3VLForConditionalGeneration"]}`,
		"scheduler/scheduler_config.json":                 `{"_class_name":"FlowMatchEulerDiscreteScheduler"}`,
		"transformer/config.json":                         `{"_class_name":"QwenImageTransformer2DModel"}`,
		"transformer/diffusion_pytorch_model.safetensors": "weights",
		"vae/config.json":                                 `{"_class_name":"AutoencoderKLQwenImage"}`,
		"vae/diffusion_pytorch_model.safetensors":         "weights",
		"processor/preprocessor_config.json":              `{}`,
		"text_encoder/config.json":                        `{"model_type":"qwen3_vl"}`,
		"text_encoder/model.safetensors":                  "weights",
	}
	t.Run("rules only", func(t *testing.T) {
		dir, size := write(t, "pipeline", pipeline)
		refusal := post(t, dir, false, http.StatusBadRequest)
		if refusal["code"] != "MODEL_DIRECTORY_REJECTED" {
			t.Fatalf("ordinary refusal: %v", refusal)
		}
		result := post(t, dir, true, http.StatusCreated)
		if !strings.Contains(fmt.Sprint(result["registration_findings"]), "unverified_component") {
			t.Fatalf("findings lost: %v", result)
		}
		id := result["id"].(float64)
		response, err := api.Get(fmt.Sprintf("/api/v1/models/%.0f", id))
		if err != nil {
			t.Fatal(err)
		}
		var detail struct {
			Nodes []struct {
				Path      string `json:"path"`
				State     string `json:"state"`
				SizeBytes int64  `json:"size_bytes"`
			} `json:"nodes"`
		}
		err = json.NewDecoder(response.Body).Decode(&detail)
		response.Body.Close()
		if err != nil || len(detail.Nodes) != 1 || detail.Nodes[0].Path != dir || detail.Nodes[0].State != "registered" || detail.Nodes[0].SizeBytes != size {
			t.Fatalf("want the directory's %d bytes: detail=%+v err=%v", size, detail, err)
		}
		if again := post(t, dir, true, http.StatusCreated); again["id"] != id {
			t.Fatal("duplicate model")
		}
		unchanged(t, dir, pipeline)
	})

	t.Run("deleting a forced parent registration preserves both models", func(t *testing.T) {
		files := map[string]string{
			"qwen/config.json":        `{"model_type":"qwen3","architectures":["Qwen3ForCausalLM"]}`,
			"qwen/model.safetensors":  "qwen weights",
			"llama/config.json":       `{"model_type":"llama","architectures":["LlamaForCausalLM"]}`,
			"llama/model.safetensors": "llama weights",
		}
		dir, _ := write(t, "two-model-library", files)
		refusal := post(t, dir, false, http.StatusBadRequest)
		params, _ := refusal["params"].(map[string]any)
		if refusal["code"] != "MODEL_DIRECTORY_REJECTED" || params["forceable"] != true {
			t.Fatalf("strict registration: %v", refusal)
		}
		result := post(t, dir, true, http.StatusCreated)
		id, ok := result["id"].(float64)
		if !ok || id <= 0 {
			t.Fatalf("missing model id: %v", result)
		}
		if body := remove(t, id, dir, http.StatusOK); body["files_kept"] != true {
			t.Fatalf("expected files_kept for the parent: %v", body)
		}
		unchanged(t, dir, files)
		for _, child := range []string{"qwen", "llama"} {
			childDir := filepath.Join(dir, child)
			registered := post(t, childDir, false, http.StatusCreated)
			if body := remove(t, registered["id"].(float64), childDir, http.StatusConflict); body["code"] != "MODEL_FILE_CHANGED" {
				t.Fatalf("expected deletion outside the storage to be refused: %v", body)
			}
		}
		unchanged(t, dir, files)
	})

	for name, c := range map[string]struct {
		files map[string]string
		check string
	}{
		"index lists a missing shard": {map[string]string{"config.json": `{"model_type":"qwen3"}`, "model-00001-of-00002.safetensors": "weights",
			"model.safetensors.index.json": `{"weight_map":{"a":"model-00001-of-00002.safetensors","b":"model-00002-of-00002.safetensors"}}`}, "declared_file_missing"},
		"broken config": {map[string]string{"config.json": "{", "model.safetensors": "weights"}, "metadata_unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := write(t, "model", c.files)
			post(t, dir, false, http.StatusBadRequest)
			result := post(t, dir, true, http.StatusCreated)
			if !strings.Contains(fmt.Sprint(result["registration_findings"]), "check:"+c.check) {
				t.Fatalf("findings lost: %v", result)
			}
			unchanged(t, dir, c.files)
		})
	}
	for name, c := range map[string]struct {
		files map[string]string
		check string
	}{
		"empty":   {map[string]string{}, "empty_model_directory"},
		"partial": {map[string]string{"config.json": `{"model_type":"qwen3"}`, "model.safetensors": "weights", "model-2.safetensors.part": "partial"}, "unfinished_download"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := write(t, "model", c.files)
			refusal := post(t, dir, true, http.StatusBadRequest)
			if refusal["code"] != "MODEL_DIRECTORY_REJECTED" || !strings.Contains(fmt.Sprint(refusal["params"]), "check:"+c.check) || !strings.Contains(fmt.Sprint(refusal["params"]), "status:fail") {
				t.Fatalf("forced refusal without the finding that refused it: %v", refusal)
			}
			unchanged(t, dir, c.files)
		})
	}
	post(t, filepath.Join(t.TempDir(), "missing"), true, http.StatusBadRequest)
}
