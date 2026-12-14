package seed

import (
	"encoding/json"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
)

func TestBuiltinSpeechExamplesCarryModelSpecificInputs(t *testing.T) {
	cases := map[string]struct {
		want     map[string]string
		minSpecs int
	}{
		"bosonai/higgs-audio-v3-tts-4b": {
			minSpecs: 2,
		},
		"mistralai/voxtral-4b-tts-2603": {
			want: map[string]string{"voice": "casual_female"}, minSpecs: 2,
		},
		"qwen/qwen3-tts-12hz-1.7b-voicedesign": {
			want: map[string]string{"task_type": "VoiceDesign", "response_format": "wav"}, minSpecs: 2,
		},
	}
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range catalog.Models {
		tc, ok := cases[model.ModelID]
		if !ok {
			continue
		}
		delete(cases, model.ModelID)
		var checked int
		for _, spec := range model.Specs {
			checked++
			t.Run(model.ModelID+"/"+spec.Name, func(t *testing.T) {
				if spec.API == nil {
					t.Fatal("missing API contract")
				}
				for _, operation := range spec.API.Operations {
					if operation.Type != inferenceapi.OperationAudioSpeech {
						continue
					}
					example, err := inferenceapi.BuildExample(operation, "tts-service")
					if err != nil {
						t.Fatal(err)
					}
					if example.Request.Endpoint != "/v1/audio/speech" || example.Request.Method != "POST" {
						t.Fatalf("request = %+v", example.Request)
					}
					var body map[string]string
					if err := json.Unmarshal(example.Request.Body, &body); err != nil {
						t.Fatal(err)
					}
					if body["model"] != "tts-service" || body["input"] == "" {
						t.Fatalf("missing model or input: %v", body)
					}
					for key, value := range tc.want {
						if body[key] != value || !strings.Contains(example.Curl, value) || !strings.Contains(example.Python, value) {
							t.Errorf("expected %s=%q in request and both examples, got %v", key, value, body)
						}
					}
					if model.ModelID != "mistralai/voxtral-4b-tts-2603" && body["voice"] != "" {
						t.Errorf("unexpected voice in %v", body)
					}
					if model.ModelID == "bosonai/higgs-audio-v3-tts-4b" && len(body) != 2 {
						t.Errorf("expected a text-only Higgs request, got %v", body)
					}
					if model.ModelID == "qwen/qwen3-tts-12hz-1.7b-voicedesign" && body["instructions"] == "" {
						t.Error("VoiceDesign example needs voice instructions")
					}
					return
				}
				t.Fatal("missing speech operation")
			})
		}
		if checked < tc.minSpecs {
			t.Errorf("%s: checked %d specs, want at least %d", model.ModelID, checked, tc.minSpecs)
		}
	}
	if len(cases) != 0 {
		t.Errorf("missing catalog models: %v", cases)
	}
}
