package inferenceapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSpeechExampleValuesStayOutOfActualRequests(t *testing.T) {
	op := Operation{
		Type: OperationAudioSpeech,
		Inputs: []InputField{
			{Name: "voice", Kind: "select"},
			{Name: "ref_audio", Kind: "audio", Encoding: "data_url"},
		},
		ExampleInput: map[string]string{"voice": "casual_female", "ref_audio": "@reference.wav"},
	}
	example, err := BuildExample(op, "speech")
	if err != nil {
		t.Fatal(err)
	}
	for name, snippet := range map[string]string{"curl": example.Curl, "python": example.Python} {
		if !strings.Contains(snippet, "reference.wav") || !strings.Contains(snippet, "base64.b64encode(audio.read())") ||
			!strings.Contains(snippet, "data:audio/wav;base64,") || !strings.Contains(snippet, "casual_female") {
			t.Errorf("%s does not encode the reference file or include the example voice:\n%s", name, snippet)
		}
	}

	actual, err := ComposeRequest(op, "speech", map[string]any{"input": "Hello"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(actual, &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 2 || body["input"] != "Hello" || body["model"] != "speech" {
		t.Fatalf("example fields leaked into request: %s", actual)
	}
}

func TestSpeechExampleRejectsInvalidDeclaredValues(t *testing.T) {
	for field, value := range map[string]string{"voice": "unknown", "ref_audio": "@/tmp/reference.wav", "speaker": "female"} {
		op := Operation{
			Type: OperationAudioSpeech,
			Inputs: []InputField{
				{Name: "voice", Kind: "select", Options: []string{"casual_female"}},
				{Name: "ref_audio", Kind: "audio", Encoding: "data_url"},
			},
			ExampleInput: map[string]string{field: value},
		}
		if _, err := BuildExample(op, "speech"); err == nil || !strings.Contains(err.Error(), "example_input."+field) {
			t.Errorf("example_input.%s = %q, want validation error, got %v", field, value, err)
		}
	}
}

func TestNormalizeSpeechExampleRejectsMultipleReferenceAudio(t *testing.T) {
	_, err := NormalizeContract(Contract{Operations: []Operation{{
		Type:         OperationAudioSpeech,
		Inputs:       []InputField{{Name: "ref_audio", Kind: "audio", Encoding: "data_url", Multiple: true}},
		ExampleInput: map[string]string{"ref_audio": "@reference.wav"},
	}}})
	if err == nil || !strings.Contains(err.Error(), "example_input.ref_audio: must name a single-valued input") {
		t.Fatalf("expected a field-specific catalog validation error, got %v", err)
	}
}
