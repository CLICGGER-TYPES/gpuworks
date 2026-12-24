package deploy

import "testing"

func TestQuickParserNamesUseTheSelectedEngine(t *testing.T) {
	for _, tc := range []struct {
		engine, key, name string
		valid             bool
	}{
		{EngineVLLM, "reasoning_parser", "bogus", false},
		{EngineSGLang, "tool_call_parser", "none", false},
		{EngineVLLM, "tool_call_parser", "qwen3", false},
		{EngineVLLM, "reasoning_parser", "qwen3", true},
		{EngineSGLang, "reasoning_parser", "deepseek-r1", true},
		{EngineVLLM, "reasoning_parser", "deepseek-r1", false},
		{EngineVLLM, "tool_call_parser", "", true},
	} {
		t.Run(tc.engine+"/"+tc.key+"/"+tc.name, func(t *testing.T) {
			_, err := Materialize(MaterializeInput{Engine: tc.engine, Raw: map[string]any{tc.key: tc.name}})
			if (err == nil) != tc.valid {
				t.Fatalf("error = %v, want valid=%t", err, tc.valid)
			}
		})
	}
}

func TestQuickParserCheckPreservesImageAndStoredNames(t *testing.T) {
	const name = "custom-image-parser"
	for _, in := range []MaterializeInput{
		{Engine: EngineVLLM, TemplateArgs: []string{"--reasoning-parser", name}},
		{Engine: EngineVLLM, ExtraArgs: []string{"--reasoning-parser", name}},
		{Engine: EngineVLLM, Base: &LaunchConfig{ReasoningParser: name}, Raw: map[string]any{"reasoning_parser": name}},
	} {
		out, err := Materialize(in)
		if err != nil || out.Quick.ReasoningParser != name {
			t.Fatalf("parser = %q, err = %v", out.Quick.ReasoningParser, err)
		}
	}
}
