package inferenceapi

import (
	"reflect"
	"testing"
)

func TestWithoutUserTurnKwargsDeepClonesAndStripsEmptyDefaults(t *testing.T) {
	input := Contract{
		Operations: []Operation{{
			Type:           OperationChat,
			UserTurnKwargs: &UserTurnKwargs{List: "translation_languages", Fields: []string{"source_lang_code", "target_lang_code"}},
			RequestDefaults: map[string]any{
				"chat_template_kwargs": map[string]any{
					"source_lang_code": "en",
					"target_lang_code": "es",
				},
			},
		}},
	}
	got := WithoutUserTurnKwargs(input)
	if got.Operations[0].UserTurnKwargs != nil || got.Operations[0].RequestDefaults != nil {
		t.Fatalf("expected nil UserTurnKwargs and RequestDefaults, got %+v", got.Operations[0])
	}
	if input.Operations[0].UserTurnKwargs == nil {
		t.Fatal("WithoutUserTurnKwargs mutated caller Operations slice")
	}
	origKwargs := input.Operations[0].RequestDefaults["chat_template_kwargs"].(map[string]any)
	if origKwargs["source_lang_code"] != "en" || origKwargs["target_lang_code"] != "es" {
		t.Fatalf("WithoutUserTurnKwargs mutated caller RequestDefaults: %+v", origKwargs)
	}
}

func TestWithTemplateUserTurnKwargsDeepClonesAndHandlesReordering(t *testing.T) {
	nested := map[string]any{"nested": []any{"keep"}}
	contract := Contract{
		Operations: []Operation{
			{Type: OperationEmbeddings, RequestDefaults: map[string]any{"dimensions": 256}},
			{
				Type: OperationChat,
				RequestDefaults: map[string]any{
					"temperature": 0.3,
					"extra":       nested,
					"chat_template_kwargs": map[string]any{
						"tone":                  "formal",
						"translation_languages": []any{"stale"},
						"nested_map":            map[string]any{"k": "v"},
					},
				},
			},
		},
	}
	template := Contract{
		Operations: []Operation{{
			Type:           OperationChat,
			UserTurnKwargs: &UserTurnKwargs{List: " translation_languages ", Fields: []string{"source_lang_code", "target_lang_code"}},
			RequestDefaults: map[string]any{
				"chat_template_kwargs": map[string]any{
					"source_lang_code": "en",
					"target_lang_code": "es",
				},
			},
		}},
	}

	got := WithTemplateUserTurnKwargs(contract, template)
	chat := got.Operations[1]
	if chat.UserTurnKwargs == nil || chat.UserTurnKwargs.List != "translation_languages" ||
		!reflect.DeepEqual(chat.UserTurnKwargs.Fields, []string{"source_lang_code", "target_lang_code"}) {
		t.Fatalf("unexpected UserTurnKwargs: %+v", chat.UserTurnKwargs)
	}
	kwargs := chat.RequestDefaults["chat_template_kwargs"].(map[string]any)
	if kwargs["tone"] != "formal" || kwargs["source_lang_code"] != "en" || kwargs["target_lang_code"] != "es" {
		t.Fatalf("unexpected chat_template_kwargs: %+v", kwargs)
	}
	if _, exists := kwargs["translation_languages"]; exists {
		t.Fatalf("list key was not stripped from defaults: %+v", kwargs)
	}

	// Mutating output must not alias either input contract.
	chat.UserTurnKwargs.Fields[0] = "mutated"
	chat.RequestDefaults["extra"].(map[string]any)["nested"].([]any)[0] = "mutated"
	kwargs["nested_map"].(map[string]any)["k"] = "mutated"

	if template.Operations[0].UserTurnKwargs.Fields[0] != "source_lang_code" {
		t.Fatal("output UserTurnKwargs aliased template")
	}
	if nested["nested"].([]any)[0] != "keep" {
		t.Fatal("output RequestDefaults aliased caller nested map/slice")
	}
	if contract.Operations[1].RequestDefaults["chat_template_kwargs"].(map[string]any)["nested_map"].(map[string]any)["k"] != "v" {
		t.Fatal("output chat_template_kwargs aliased caller nested map")
	}
}

func TestWithTemplateUserTurnKwargsSkipsInvalidTemplateDeclarations(t *testing.T) {
	base := Contract{
		Operations: []Operation{{
			Type: OperationChat,
			RequestDefaults: map[string]any{
				"chat_template_kwargs": "not-a-map",
			},
		}},
	}
	for _, tc := range []struct {
		name     string
		template Operation
	}{
		{
			name: "missing chat_template_kwargs",
			template: Operation{
				Type:           OperationChat,
				UserTurnKwargs: &UserTurnKwargs{List: "translation_languages", Fields: []string{"source_lang_code"}},
			},
		},
		{
			name: "non-string field default",
			template: Operation{
				Type:           OperationChat,
				UserTurnKwargs: &UserTurnKwargs{List: "translation_languages", Fields: []string{"source_lang_code"}},
				RequestDefaults: map[string]any{
					"chat_template_kwargs": map[string]any{"source_lang_code": 42},
				},
			},
		},
		{
			name: "non-chat operation",
			template: Operation{
				Type:           OperationEmbeddings,
				UserTurnKwargs: &UserTurnKwargs{List: "translation_languages", Fields: []string{"source_lang_code"}},
				RequestDefaults: map[string]any{
					"chat_template_kwargs": map[string]any{"source_lang_code": "en"},
				},
			},
		},
		{
			name: "empty list name",
			template: Operation{
				Type:           OperationChat,
				UserTurnKwargs: &UserTurnKwargs{List: "   ", Fields: []string{"source_lang_code"}},
				RequestDefaults: map[string]any{
					"chat_template_kwargs": map[string]any{"source_lang_code": "en"},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := WithTemplateUserTurnKwargs(base, Contract{Operations: []Operation{tc.template}})
			if got.Operations[0].UserTurnKwargs != nil {
				t.Fatalf("invalid declaration applied: %+v", got.Operations[0].UserTurnKwargs)
			}
			if got.Operations[0].RequestDefaults["chat_template_kwargs"] != "not-a-map" {
				t.Fatalf("request_defaults modified unexpectedly: %+v", got.Operations[0].RequestDefaults)
			}
		})
	}
}
