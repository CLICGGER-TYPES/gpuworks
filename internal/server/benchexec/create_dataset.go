package benchexec

import (
	"bytes"
	"encoding/json"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/bench/dataset"
)

// CheckDataset reads a new run's dataset document strictly and checks it. It
// answers the configuration, for an agentic workload with its preset expanded.
// A retired kind that stored runs may still name passes: the caller refuses it
// for a new run.
//
// A refusal is BENCHMARK_AGENTIC_CONFIG_INVALID whatever the kind; its detail
// says what is wrong.
func CheckDataset(raw json.RawMessage) (dataset.Config, error) {
	config, err := readDataset(raw)
	if err != nil {
		return config, invalid(productError(messages.ErrorBenchmarkAgenticInvalid, "invalid benchmark dataset config", map[string]any{"detail": err.Error()}))
	}
	return config, nil
}

func readDataset(raw json.RawMessage) (dataset.Config, error) {
	var config dataset.Config
	if err := decodeConfig(raw, &config); err != nil {
		return config, err
	}
	switch config.Kind {
	case "", "random", "multiturn", "imported", "agentic", "agenttrace":
	default:
		return config, fmt.Errorf("unknown dataset kind %q", config.Kind)
	}
	for _, field := range []struct {
		name  string
		value int
	}{{"input_tokens", config.InputTokens}, {"output_tokens", config.OutputTokens}, {"turns", config.Turns}, {"mean_input_tokens", config.MeanInputTokens}} {
		if field.value < 0 {
			return config, fmt.Errorf("dataset.%s cannot be negative", field.name)
		}
	}
	if config.Kind == "agentic" {
		return dataset.ExpandAgenticConfig(config)
	}
	if config.Kind == "imported" {
		if len(config.Samples) == 0 {
			return config, fmt.Errorf("imported dataset has no samples")
		}
		for i, sample := range config.Samples {
			if len(sample.Messages) == 0 {
				return config, fmt.Errorf("dataset.samples[%d] has no messages", i)
			}
			for _, turns := range [][]dataset.Message{sample.Messages, sample.FollowUps} {
				for _, message := range turns {
					if message.Role == "" || message.Content == "" {
						return config, fmt.Errorf("dataset.samples[%d] message requires role and content", i)
					}
				}
			}
			if sample.InputTokens < 0 || sample.OutputTokens < 0 || sample.WaitMillis < 0 {
				return config, fmt.Errorf("dataset.samples[%d] lengths and wait_millis cannot be negative", i)
			}
		}
	}
	return config, nil
}

// decodeConfig reads a configuration document of a create strictly: one
// object, with no key its type does not declare. Stored documents remain
// backward compatible in the execution readers.
func decodeConfig(raw json.RawMessage, dst any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return fmt.Errorf("benchmark configuration must be an object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}
