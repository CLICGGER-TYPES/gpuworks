package api

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/pkg/bench/dataset"
	"gpuworks.ai/gpuworks/pkg/bench/search"
)

func benchmarkSearchLengths(raw json.RawMessage, config dataset.Config) json.RawMessage {
	if config.Kind == "agentic" {
		return raw
	}
	doc, _ := search.ParseDocument(raw)
	resolved := doc.WithLengthDefaults(config.InputTokens, config.OutputTokens)
	if len(doc.ISL) == len(resolved.ISL) && len(doc.OSL) == len(resolved.OSL) {
		return raw
	}
	// Persist dimensions for older agents while retaining all other explicit
	// settings, including zero-valued choices such as disabled warmup.
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return raw
	}
	if len(doc.ISL) == 0 && len(resolved.ISL) > 0 {
		fields["isl"], _ = json.Marshal(resolved.ISL)
	}
	if len(doc.OSL) == 0 && len(resolved.OSL) > 0 {
		fields["osl"], _ = json.Marshal(resolved.OSL)
	}
	normalized, _ := json.Marshal(fields)
	return normalized
}
