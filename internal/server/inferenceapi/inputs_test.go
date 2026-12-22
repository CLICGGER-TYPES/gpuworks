package inferenceapi

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/pkg/localization"
)

func TestNormalizeRequestDeclarationsRejectsConflictingOrInvalidFields(t *testing.T) {
	for _, tc := range []struct {
		name, op, field string
		input           InputField
		defaults        map[string]any
	}{
		{"empty name", OperationChat, "name", InputField{Kind: "text"}, nil},
		{"reserved model", OperationChat, "model", InputField{Name: "model", Kind: "text"}, nil},
		{"primary input", OperationChat, "messages", InputField{Name: "messages", Kind: "json"}, nil},
		{"kind", OperationChat, "parameter", InputField{Name: "parameter", Kind: "boolean"}, nil},
		{"text encoding", OperationChat, "parameter", InputField{Name: "parameter", Kind: "text", Encoding: "data_url"}, nil},
		{"media encoding", OperationChat, "parameter", InputField{Name: "parameter", Kind: "audio", Encoding: "base64"}, nil},
		{"missing media encoding", OperationChat, "parameter", InputField{Name: "parameter", Kind: "audio"}, nil},
		{"unsupported multipart", OperationAudioSpeech, "parameter", InputField{Name: "parameter", Kind: "audio", Encoding: "multipart"}, nil},
		{"empty options", OperationChat, "parameter", InputField{Name: "parameter", Kind: "select"}, nil},
		{"unregistered voice discovery", OperationChat, "voice", InputField{Name: "voice", Kind: "select"}, nil},
		{"wrong select default", OperationChat, "parameter", InputField{Name: "parameter", Kind: "select", Options: []string{"yes"}, Default: "no"}, nil},
		{"nonstring select default", OperationChat, "parameter", InputField{Name: "parameter", Kind: "select", Options: []string{"yes"}, Default: 1}, nil},
		{"empty option", OperationChat, "parameter", InputField{Name: "parameter", Kind: "select", Options: []string{""}}, nil},
		{"duplicate option", OperationChat, "parameter", InputField{Name: "parameter", Kind: "select", Options: []string{"yes", "yes"}}, nil},
		{"nonselect options", OperationChat, "parameter", InputField{Name: "parameter", Kind: "text", Options: []string{"yes"}}, nil},
		{"number default", OperationChat, "parameter", InputField{Name: "parameter", Kind: "number", Default: "1"}, nil},
		{"text default", OperationChat, "parameter", InputField{Name: "parameter", Kind: "text", Default: true}, nil},
		{"nonfinite default", OperationChat, "parameter", InputField{Name: "parameter", Kind: "number", Default: math.NaN()}, nil},
		{"discovered default", OperationAudioSpeech, "voice", InputField{Name: "voice", Kind: "select", Default: "alloy"}, nil},
		{"model default", OperationChat, "model", InputField{Name: "parameter", Kind: "text"}, map[string]any{"model": "other"}},
		{"primary default", OperationChat, "messages", InputField{Name: "parameter", Kind: "text"}, map[string]any{"messages": []any{}}},
		{"input default collision", OperationChat, "parameter", InputField{Name: "parameter", Kind: "text"}, map[string]any{"parameter": "value"}},
		{"non JSON default", OperationChat, "request_defaults", InputField{Name: "parameter", Kind: "text"}, map[string]any{"value": math.Inf(1)}},
		{"multiple on text", OperationDecide, "extra", InputField{Name: "extra", Kind: "text", Multiple: true}, nil},
		{"multiple on number", OperationDecide, "extra", InputField{Name: "extra", Kind: "number", Multiple: true}, nil},
		{"multiple on json", OperationDecide, "extra", InputField{Name: "extra", Kind: "json", Multiple: true}, nil},
		{"negative max_items", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", Multiple: true, MaxItems: -1}, nil},
		{"max_items without multiple", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", MaxItems: 2}, nil},
		{"negative max_bytes", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", MaxBytes: -1}, nil},
		{"max_bytes on non-media", OperationDecide, "extra", InputField{Name: "extra", Kind: "text", MaxBytes: 1024}, nil},
		{"formats on non-media", OperationDecide, "extra", InputField{Name: "extra", Kind: "text", Formats: []MediaFormat{{MIME: "audio/wav"}}}, nil},
		{"wrong media major mime", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", Formats: []MediaFormat{{MIME: "image/png"}}}, nil},
		{"parameterized mime", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", Formats: []MediaFormat{{MIME: "audio/wav; rate=16000"}}}, nil},
		{"duplicate format mime", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", Formats: []MediaFormat{{MIME: "audio/wav"}, {MIME: "AUDIO/WAV"}}}, nil},
		{"extension missing dot", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", Formats: []MediaFormat{{MIME: "audio/wav", Extensions: []string{"wav"}}}}, nil},
		{"duplicate extension across formats", OperationDecide, "audios", InputField{Name: "audios", Kind: "audio", Encoding: "data_url", Formats: []MediaFormat{{MIME: "audio/wav", Extensions: []string{".wav"}}, {MIME: "audio/x-wav", Extensions: []string{".WAV"}}}}, nil},
		{"defaults_by_count without multiple", OperationDecide, "audio_roles", InputField{Name: "audio_roles", Kind: "select", Options: []string{"input"}, DefaultsByCount: [][]string{{"input"}}}, nil},
		{"defaults_by_count with default", OperationDecide, "audio_roles", InputField{Name: "audio_roles", Kind: "select", Multiple: true, Options: []string{"input"}, Default: []string{"input"}, DefaultsByCount: [][]string{{"input"}}}, nil},
		{"defaults_by_count exceeds max_items", OperationDecide, "audio_roles", InputField{Name: "audio_roles", Kind: "select", Multiple: true, MaxItems: 1, Options: []string{"input"}, DefaultsByCount: [][]string{{"input"}, {"input", "input"}}}, nil},
		{"defaults_by_count wrong row length", OperationDecide, "audio_roles", InputField{Name: "audio_roles", Kind: "select", Multiple: true, Options: []string{"input", "reference"}, DefaultsByCount: [][]string{{"input"}, {"reference"}}}, nil},
		{"defaults_by_count option mismatch", OperationDecide, "audio_roles", InputField{Name: "audio_roles", Kind: "select", Multiple: true, Options: []string{"input"}, DefaultsByCount: [][]string{{"unknown"}}}, nil},
		{"empty multiple default", OperationDecide, "audio_roles", InputField{Name: "audio_roles", Kind: "select", Multiple: true, Options: []string{"input"}, Default: []string{}}, nil},
		{"multiple default exceeds max_items", OperationDecide, "audio_roles", InputField{Name: "audio_roles", Kind: "select", Multiple: true, MaxItems: 1, Options: []string{"input"}, Default: []string{"input", "input"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeContract(Contract{Operations: []Operation{{Type: tc.op, Inputs: []InputField{tc.input}, RequestDefaults: tc.defaults}}})
			if err == nil || !strings.Contains(err.Error(), tc.op) || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("error=%v must identify %s/%s", err, tc.op, tc.field)
			}
		})
	}
	_, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationChat, Inputs: []InputField{{Name: "extra", Kind: "text"}, {Name: "extra", Kind: "json"}}}}})
	if err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("duplicate inputs error=%v", err)
	}
}

func TestRequestDeclarationNormalizationPreservesOrderAndOwnsCopies(t *testing.T) {
	input := Contract{Operations: []Operation{{Type: OperationAudioSpeech, RequestDefaults: map[string]any{"nested": map[string]any{"key": "original"}}, Inputs: []InputField{
		{Name: "voice", Kind: "select", Label: localization.Text{"en": "Voice", "zh-CN": "音色"}},
		{Name: "language", Kind: "select", Options: []string{"Auto", "Chinese"}, Default: "Auto"},
		{Name: "ref_audio", Kind: "audio", Encoding: "data_url"},
	}}}}
	got, err := NormalizeContract(input)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(got)
	roundTrip, ok := contractFromJSON(before)
	if !ok || !reflect.DeepEqual(got, roundTrip) {
		t.Fatalf("round trip=%+v", roundTrip)
	}
	got.Operations[0].RequestDefaults["nested"].(map[string]any)["key"] = "changed"
	got.Operations[0].Inputs[0].Label["en"] = "changed"
	got.Operations[0].Inputs[1].Options[0] = "changed"
	inputWire, _ := json.Marshal(input)
	if strings.Contains(string(inputWire), "changed") {
		t.Fatalf("input mutated: %s", inputWire)
	}
	legacy, ok := contractFromJSON(json.RawMessage(`{"operations":[{"type":"openai.chat"}]}`))
	if !ok || legacy.Operations[0].Inputs == nil || len(legacy.Operations[0].Inputs) != 0 {
		t.Fatalf("legacy inputs=%+v", legacy)
	}
	if _, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationAudioTranscribe, Inputs: []InputField{{Name: "reference", Kind: "file", Encoding: "multipart"}}}}}); err != nil {
		t.Fatal(err)
	}

	// Media formats and count-based select defaults normalize case and own deep copies.
	audioContract := Contract{Operations: []Operation{{
		Type: OperationDecide,
		Inputs: []InputField{
			{
				Name: "audios", Kind: "audio", Encoding: "data_url", Required: true,
				Multiple: true, MaxItems: 2, MaxBytes: 20 << 20,
				Formats: []MediaFormat{{MIME: " AUDIO/WAV ", Extensions: []string{" .WAV ", ".wave"}}},
			},
			{
				Name: "audio_roles", Kind: "select", Multiple: true, MaxItems: 2,
				Options:         []string{"input", "reference", "comparison"},
				DefaultsByCount: [][]string{{"input"}, {"reference", "comparison"}},
			},
		},
	}}}
	normalizedAudio, err := NormalizeContract(audioContract)
	if err != nil {
		t.Fatal(err)
	}
	if normalizedAudio.Operations[0].Inputs[0].Formats[0].MIME != "audio/wav" || normalizedAudio.Operations[0].Inputs[0].Formats[0].Extensions[0] != ".wav" {
		t.Fatalf("normalized formats = %+v", normalizedAudio.Operations[0].Inputs[0].Formats)
	}
	normalizedAudio.Operations[0].Inputs[0].Formats[0].Extensions[0] = ".mutated"
	normalizedAudio.Operations[0].Inputs[1].DefaultsByCount[1][0] = "mutated"
	if audioContract.Operations[0].Inputs[0].Formats[0].Extensions[0] == ".mutated" || audioContract.Operations[0].Inputs[1].DefaultsByCount[1][0] == "mutated" {
		t.Fatal("NormalizeContract aliased Formats or DefaultsByCount slices")
	}

	// Pre-existing Jev persisted operations (with example_input or empty inputs,
	// without the new InputField attributes) continue normalizing identically.
	legacyJevRaw := json.RawMessage(`{"operations":[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream","request_encoding":"json","inputs":[],"example_input":{"message":"ask"}},{"type":"systemone.decide","endpoint":"/v1/systemone","mode":"sync","request_encoding":"json","inputs":[],"example_input":{"questions":"{\"q\":{\"type\":\"noul\",\"instructions\":\"Is anyone speaking?\"}}"}}]}`)
	legacyJev, ok := contractFromJSON(legacyJevRaw)
	if !ok || len(legacyJev.Operations) != 2 || len(legacyJev.Operations[1].Inputs) != 0 {
		t.Fatalf("legacy Jev contract failed normalization: ok=%v contract=%+v", ok, legacyJev)
	}
}

func TestUserTurnKwargsContract(t *testing.T) {
	const raw = `{"operations":[{"type":"openai.chat","request_defaults":{"chat_template_kwargs":{"tone":"plain"}},"user_turn_kwargs":{"list":"tones","fields":["tone"]}}]}`
	got, ok := contractFromJSON(json.RawMessage(raw))
	if !ok || got.Operations[0].UserTurnKwargs == nil || !reflect.DeepEqual(*got.Operations[0].UserTurnKwargs, UserTurnKwargs{List: "tones", Fields: []string{"tone"}}) {
		t.Fatalf("missing turn declaration: %+v", got)
	}
	for _, invalid := range []string{
		strings.Replace(raw, "openai.chat", "openai.embeddings", 1),
		strings.Replace(raw, `"list":"tones"`, `"list":"tone"`, 1),
		strings.Replace(raw, `["tone"]`, `["tone","tone"]`, 1),
		strings.Replace(raw, `["tone"]`, `["undeclared"]`, 1),
		strings.Replace(raw, `"plain"`, `true`, 1),
	} {
		if _, ok := contractFromJSON(json.RawMessage(invalid)); ok {
			t.Errorf("accepted %s", invalid)
		}
	}
}
