package deployment

import (
	"encoding/json"
	"maps"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestRequestExampleUsesTheSelectedSpecTurnDefaults(t *testing.T) {
	model := &store.Model{Operations: `[{"type":"openai.chat","request_defaults":{"temperature":0.35,"chat_template_kwargs":{"tone":"formal"}}}]`}
	for _, tc := range []struct {
		name     string
		snapshot string
		want     map[string]string
	}{
		{
			name:     "TranslateGemma PPU",
			snapshot: `{"api":{"operations":[{"type":"openai.chat","user_turn_kwargs":{"list":"translation_languages","fields":["source_lang_code","target_lang_code"]},"request_defaults":{"temperature":0.9,"chat_template_kwargs":{"source_lang_code":"en","target_lang_code":"es"}}}]}}`,
			want:     map[string]string{"tone": "formal", "source_lang_code": "en", "target_lang_code": "es"},
		},
		{
			name:     "TranslateGemma NVIDIA",
			snapshot: `{"api":{"operations":[{"type":"openai.chat"}]}}`,
			want:     map[string]string{"tone": "formal"},
		},
		{
			name:     "old snapshot without API",
			snapshot: `{"spec_name":"chat"}`,
			want:     map[string]string{"tone": "formal"},
		},
		{
			name:     "truncated snapshot",
			snapshot: `{"api":{"operations":[{"type":"openai.chat","user_turn_kwargs":{"list":"translation_languages","fields":["source_lang_code","target_lang_code"]}`,
			want:     map[string]string{"tone": "formal"},
		},
		{
			name:     "snapshot without required turn defaults",
			snapshot: `{"api":{"operations":[{"type":"openai.chat","user_turn_kwargs":{"list":"translation_languages","fields":["source_lang_code","target_lang_code"]},"request_defaults":{"chat_template_kwargs":{"source_lang_code":"en"}}}]}}`,
			want:     map[string]string{"tone": "formal"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := &store.Deployment{TemplateID: 1, ServedName: "translation", CatalogSelectionSnapshot: tc.snapshot}
			example, err := RequestExample(nil, dep, model, "https://example.test")
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Model          string            `json:"model"`
				Temperature    float64           `json:"temperature"`
				TemplateKwargs map[string]string `json:"chat_template_kwargs"`
			}
			if err := json.Unmarshal(example.Request.Body, &body); err != nil {
				t.Fatal(err)
			}
			if body.Model != dep.ServedName || body.Temperature != 0.35 || !maps.Equal(body.TemplateKwargs, tc.want) {
				t.Fatalf("request body = %s, want model %q, temperature 0.35 and template kwargs %v",
					example.Request.Body, dep.ServedName, tc.want)
			}
		})
	}
}
