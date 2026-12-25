package deploy

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-1102: a quick_params key that neither the parameter dictionary nor the
// launch configuration has was accepted and then dropped: a misspelt key, or
// an engine flag the dictionary does not carry (vLLM's block_size), left a
// deployment running without it and nothing said so. The request is refused
// with REQUEST_FIELD_UNKNOWN and the key's path, the code and path grammar
// ADR 0114 gives every request field. Such a flag belongs in extra_args.
func TestMaterializeRefusesAQuickParamsKeyNothingReads(t *testing.T) {
	for name, tc := range map[string]struct {
		in    MaterializeInput
		field string
	}{
		"a misspelt key":                       {MaterializeInput{Engine: EngineVLLM, Raw: map[string]any{"max_model_len": 2048, "max_model_lenn": 4096}}, "quick_params.max_model_lenn"},
		"an engine flag not in the dictionary": {MaterializeInput{Engine: EngineVLLM, Raw: map[string]any{"block_size": 16}}, "quick_params.block_size"},
		"a null value":                         {MaterializeInput{Engine: EngineSGLang, Raw: map[string]any{"totally_bogus_key": nil}}, "quick_params.totally_bogus_key"},
		"the first by name of several":         {MaterializeInput{Engine: EngineVLLM, Raw: map[string]any{"swap_space_gib": 4, "block_size": 16}}, "quick_params.block_size"},
		"an edit":                              {MaterializeInput{Engine: EngineVLLM, FieldRoot: "deployment.", Base: &LaunchConfig{MaxModelLen: 2048}, Raw: map[string]any{"max_model_len": 2048, "disable_log_requests": true}}, "deployment.quick_params.disable_log_requests"},
		"an engine with no dictionary":         {MaterializeInput{Engine: "callable", Raw: map[string]any{"bogus": 1}}, "quick_params.bogus"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Materialize(tc.in)
			var product *messages.ProductError
			if !errors.As(err, &product) || product.Code() != messages.ErrorRequestFieldUnknown {
				t.Fatalf("error = %v, want %s", err, messages.ErrorRequestFieldUnknown)
			}
			if got := product.Params()["field"]; got != tc.field {
				t.Fatalf("params.field = %v, want %s", got, tc.field)
			}
		})
	}
}

// What a reader does take stays accepted: a dictionary key of the engine, a
// dictionary key only another engine has a flag for (validation judges it),
// a launch-configuration field with no dictionary row (cpu_cores), and a key
// a field of the request owns keeps its own refusal. A stored row is never
// refused: the startup normalization reads rows written before this rule.
func TestMaterializeKeepsEveryQuickParamsKeyAReaderTakes(t *testing.T) {
	for name, in := range map[string]MaterializeInput{
		"a dictionary key":             {Engine: EngineVLLM, Raw: map[string]any{"max_model_len": 2048}},
		"another engine's key":         {Engine: EngineVLLM, Raw: map[string]any{"watermark": 0.01}},
		"a launch field without a row": {Engine: EngineVLLM, Raw: map[string]any{"cpu_cores": 4}},
		"the backend selector":         {Engine: EngineSGLang, Raw: map[string]any{paramKVOffloadBackend: "lmcache"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Materialize(in); err != nil {
				t.Fatalf("Materialize = %v", err)
			}
		})
	}
	_, err := Materialize(MaterializeInput{Engine: EngineVLLM, Raw: map[string]any{"tensor_parallel_size": 2, "aaa_bogus": 1}})
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorRequestFieldMisplaced {
		t.Fatalf("a field-owned key = %v, want %s first", err, messages.ErrorRequestFieldMisplaced)
	}
	if _, err := materialize(MaterializeInput{Engine: EngineVLLM, Raw: map[string]any{"block_size": 16, "max_model_len": 2048}}, true); err != nil {
		t.Fatalf("a stored row = %v: rows are read as they are", err)
	}
	// The draft of such a row states only what a request may: sent back
	// unchanged it is accepted.
	draft := RequestQuickParams(map[string]any{"block_size": 16, "max_model_len": 2048, "cpu_cores": 4, "served_model_name": "x"})
	if len(draft) != 2 || draft["max_model_len"] != 2048 || draft["cpu_cores"] != 4 {
		t.Fatalf("draft = %v, want the keys a request may state", draft)
	}
}
