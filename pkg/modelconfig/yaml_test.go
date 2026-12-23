package modelconfig

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func decodeStrict(t *testing.T, text string) (*Config, error) {
	t.Helper()
	var document struct {
		ModelConfig *Config `yaml:"model_config"`
	}
	decoder := yaml.NewDecoder(strings.NewReader(text))
	decoder.KnownFields(true)
	err := decoder.Decode(&document)
	return document.ModelConfig, err
}

func TestUnmarshalYAMLLeavesOutUnknownKeysAndListsThem(t *testing.T) {
	config, err := decodeStrict(t, `model_config:
  num_hidden_layers: 40
  future_width: 7
  rope_scaling: {type: yarn, factor: 4}
  vision_config: {patch_size: 14, future_patch: 2}
  text_config: {hidden_size: 5120, future_nested: [1, 2]}
`)
	if err != nil {
		t.Fatal(err)
	}
	if config.NumHiddenLayers != 40 || config.VisionConfig.PatchSize != 14 || config.TextConfig.HiddenSize != 5120 || config.RopeScaling["type"] != "yarn" {
		t.Fatalf("known keys were lost: %+v", config)
	}
	want := []string{"future_width", "text_config.future_nested", "vision_config.future_patch"}
	if !reflect.DeepEqual(config.UnknownKeys(), want) {
		t.Fatalf("unknown keys = %v, want %v", config.UnknownKeys(), want)
	}
	out, err := yaml.Marshal(config)
	if err != nil || strings.Contains(string(out), "future") || strings.Contains(string(out), "unknown") {
		t.Fatalf("written back as:\n%s (err %v)", out, err)
	}
}

func TestUnmarshalYAMLKeepsRefusingAWrongType(t *testing.T) {
	_, err := decodeStrict(t, "model_config:\n  num_hidden_layers: forty\n")
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("error = %v, want the offending line", err)
	}
}

func TestUnmarshalYAMLOfAKnownDeclarationListsNothing(t *testing.T) {
	config, err := decodeStrict(t, "model_config: {kv_cache: false, engram_head_dim: 256}\n")
	if err != nil || config.UnknownKeys() != nil || config.KVCache == nil || *config.KVCache {
		t.Fatalf("config = %+v err = %v", config, err)
	}
}
