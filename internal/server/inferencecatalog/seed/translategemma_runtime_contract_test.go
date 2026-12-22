package seed

import (
	"encoding/json"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
)

func TestTranslateGemmaUsesOpenAIContentParts(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range catalog.Models {
		if model.ModelID != "google/translategemma-27b-it" {
			continue
		}
		found := 0
		for _, spec := range model.Specs {
			if spec.GPUs.Vendor != "nvidia" || spec.GPUs.CC != ">=8.0" {
				continue
			}
			found++
			index := slices.Index(spec.Args, "--chat-template-content-format")
			if index < 0 || index+1 >= len(spec.Args) || spec.Args[index+1] != "openai" {
				t.Fatalf("%s args=%v, want --chat-template-content-format openai", spec.Name, spec.Args)
			}
		}
		if found != 2 {
			t.Fatalf("NVIDIA TranslateGemma profiles=%d, want 2", found)
		}
		return
	}
	t.Fatal("TranslateGemma model not found")
}

func TestTranslateGemmaPPUChatExampleMatchesRunner(t *testing.T) {
	const templatePath = "/tmp/gpuworks-translategemma.jinja"
	for _, tc := range []struct{ model, spec string }{
		{"google/translategemma-4b-it", "bf16-vllm-ppu-10042cb0"},
		{"google/translategemma-27b-it", "bf16-vllm-ppu-7d10f0b7"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			_, spec := catalogSpec(t, tc.model, tc.spec)
			if !containsArgumentPair(spec.Args, "--chat-template", templatePath) ||
				!containsArgumentPair(spec.Args, "--chat-template-content-format", "openai") {
				t.Fatalf("launch does not load the adapted template: %v", spec.Args)
			}
			if args := spec.PreStartArgv; len(args) != 5 || args[0] != "python3" || args[1] != "-c" ||
				args[3] != "${MODEL_PATH}" || args[4] != templatePath {
				t.Fatalf("launch does not generate the adapted template from the mounted model: %v", args)
			}
			if spec.API == nil || len(spec.API.Operations) != 1 {
				t.Fatal("expected one chat operation")
			}
			op := spec.API.Operations[0]
			if op.UserTurnKwargs == nil || op.UserTurnKwargs.List != "translation_languages" ||
				!slices.Equal(op.UserTurnKwargs.Fields, []string{"source_lang_code", "target_lang_code"}) {
				t.Fatalf("missing per-turn language declaration: %+v", op.UserTurnKwargs)
			}
			example, err := inferenceapi.BuildExample(op, "translation")
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Model    string
				Messages []struct{ Role, Content string }
				Stream   bool
				Kwargs   map[string]string `json:"chat_template_kwargs"`
			}
			if err := json.Unmarshal(example.Request.Body, &body); err != nil {
				t.Fatal(err)
			}
			if example.Request.Endpoint != "/v1/chat/completions" || body.Model != "translation" || !body.Stream ||
				len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content == "" ||
				body.Kwargs["source_lang_code"] != "en" || body.Kwargs["target_lang_code"] != "es" {
				t.Fatalf("invalid translation example: %s", example.Request.Body)
			}
		})
	}
}

func TestSmallQwen35PPUDefaultsToDirectChat(t *testing.T) {
	for _, tc := range []struct{ model, spec string }{
		{"qwen/qwen3.5-0.8b", "bf16-vllm-ppu-2fc06364"},
		{"qwen/qwen3.5-2b", "bf16-vllm-ppu-15852e8c"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			_, spec := catalogSpec(t, tc.model, tc.spec)
			if !slices.Contains(spec.Args, "--default-chat-template-kwargs.enable_thinking=false") ||
				!containsArgumentPair(spec.Args, "--reasoning-parser", "qwen3") {
				t.Fatalf("want direct replies by default while keeping the reasoning parser: %v", spec.Args)
			}
		})
	}
}
