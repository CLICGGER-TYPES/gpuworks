package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestSpeechExampleUsesUpdatedCatalogForExistingModel(t *testing.T) {
	h, _ := evaluateFixtureWorld(t)
	st := h.d.Store
	h.d.Online = func(string) bool { return true }
	node, err := st.RegisterNode("speech-ppu", store.HashToken("fixture"), "speech-ppu")
	if err != nil {
		t.Fatal(err)
	}
	sys := proto.SysInfo{Hostname: "speech-ppu", OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "ppu", Framework: "hggc", FrameworkVersion: "13.0"}
	gpus := []proto.GPUInfo{{Vendor: "ppu", Name: "PPU ZW810E", MemoryTotalBytes: 96 << 30, Healthy: true}}
	if err := st.UpdateNodeStatus(node.UUID, proto.NodeStatus{Sys: sys, GPUs: gpus}); err != nil {
		t.Fatal(err)
	}
	const modelID = "mistralai/voxtral-4b-tts-2603"
	const specName = "bf16-vllm-ppu-b81be46c"
	model, err := st.UpsertModel(&store.Model{
		Name: modelID, Source: "huggingface", SourceID: "mistralai/Voxtral-4B-TTS-2603",
		Revision: "b81be46c3777f88621676791b512bb01dc1cb970", WeightBytes: 8004752248,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertModelFile(&store.ModelFile{NodeID: node.ID, ModelID: model.ID, Path: "/models/speech", State: proto.MFPresent}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../inferencecatalog/seed/catalog/models/" + modelID + "/model.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var rawModel inferencecatalog.InferenceModel
	if err := yaml.Unmarshal(data, &rawModel); err != nil {
		t.Fatal(err)
	}
	applyCatalog := func(legacy bool) uint {
		t.Helper()
		rows, err := inferencecatalog.ToFlatStoreModels(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{rawModel}})
		if err != nil {
			t.Fatal(err)
		}
		if legacy {
			for i := range rows[0].Specs {
				spec := &rows[0].Specs[i]
				var contract inferenceapi.Contract
				if err := json.Unmarshal([]byte(spec.APIContract), &contract); err != nil {
					t.Fatal(err)
				}
				for j := range contract.Operations {
					delete(contract.Operations[j].ExampleInput, "voice")
				}
				encoded, err := json.Marshal(contract)
				if err != nil {
					t.Fatal(err)
				}
				spec.APIContract = string(encoded)
			}
		}
		if err := st.ReconcileInferenceCatalog(rows); err != nil {
			t.Fatal(err)
		}
		tpl, err := st.InferenceModelByModelID(modelID)
		if err != nil {
			t.Fatal(err)
		}
		return tpl.ID
	}
	deploy := func(name string, templateID uint) dto.Deployment {
		t.Helper()
		return createTemplateDeployment(t, h, map[string]any{
			"name": name, "served_name": name, "template_id": templateID, "model_id": model.ID,
			"template_spec_name": specName, "node_uuid": node.UUID, "engine": "vllm", "target_vendor": "ppu",
		})
	}
	checkVoice := func(ex *inferenceapi.Example, want string) {
		t.Helper()
		if ex == nil {
			t.Fatal("missing example")
		}
		var body map[string]string
		if err := json.Unmarshal(ex.Request.Body, &body); err != nil || body["voice"] != want {
			t.Fatalf("example body = %s, want voice %q, err = %v", ex.Request.Body, want, err)
		}
	}
	checkDeployment := func(dep dto.Deployment, voice string) {
		t.Helper()
		rec := getExample(t, h, dep.ID, "")
		var ex inferenceapi.Example
		if err := json.Unmarshal(rec.Body.Bytes(), &ex); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("example = %d %s (%v)", rec.Code, rec.Body.String(), err)
		}
		checkVoice(&ex, voice)
	}
	before := deploy("speech-before", applyCatalog(true))
	checkDeployment(before, "")
	after := deploy("speech-after", applyCatalog(false))
	if before.ModelID != model.ID || after.ModelID != model.ID {
		t.Fatalf("expected reuse of model %d, got %d and %d", model.ID, before.ModelID, after.ModelID)
	}
	checkDeployment(before, "casual_female")
	checkDeployment(after, "casual_female")

	if _, err := st.CreateInstance(&store.Instance{UUID: "speech-instance", DeploymentID: after.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 30000}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.playgroundModels(rec, httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil))
	var catalog dto.PlaygroundCatalog
	if err := json.Unmarshal(rec.Body.Bytes(), &catalog); rec.Code != http.StatusOK || err != nil || len(catalog.Models) != 1 || len(catalog.Models[0].Operations) != 1 {
		t.Fatalf("playground catalog = %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	checkVoice(catalog.Models[0].Operations[0].Example, "casual_female")

	row, err := st.GetModel(model.ID)
	if err != nil {
		t.Fatal(err)
	}
	contract := inferenceapi.ModelContract(row)
	if len(contract.Operations) != 1 || contract.Operations[0].ExampleInput["voice"] != "" {
		t.Fatalf("persisted contract changed: %s", row.Operations)
	}
	defaultRequest, err := inferenceapi.ComposeRequest(contract.Operations[0], "speech-after", map[string]any{"input": "Hello"}, nil, nil)
	if err != nil || string(defaultRequest) != `{"input":"Hello","model":"speech-after"}` {
		t.Fatalf("example voice leaked into the real request: %s (%v)", defaultRequest, err)
	}
	request, err := inferenceapi.ComposeRequest(contract.Operations[0], "speech-after", map[string]any{"input": "Hello"}, map[string]any{"voice": "casual_male"}, nil)
	var body map[string]string
	if err != nil || json.Unmarshal(request, &body) != nil || body["voice"] != "casual_male" {
		t.Fatalf("user-selected voice lost: %s (%v)", request, err)
	}

	contract.Operations[0].ExampleInput = map[string]string{"voice": "casual_male"}
	encoded, err := json.Marshal(contract.Operations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetModelInferenceConfig(model.ID, string(encoded), ""); err != nil {
		t.Fatal(err)
	}
	checkDeployment(after, "casual_male")
}
