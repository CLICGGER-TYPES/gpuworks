package seed

import "testing"

// An import ignores the model_config keys it does not use, so nothing but this
// test catches a misspelt one in the built-in catalog.
func TestBuiltinModelConfigsStateOnlyKeysThePlatformUses(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	declared := 0
	for _, model := range catalog.Models {
		if model.ModelConfig == nil {
			continue
		}
		declared++
		if len(model.ModelConfig.UnknownKeys) > 0 {
			t.Errorf("%s: model_config has unknown keys %v", model.ModelID, model.ModelConfig.UnknownKeys)
		}
	}
	if declared == 0 {
		t.Fatal("no built-in model declares a model_config")
	}
}
