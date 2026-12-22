package templateexport

import (
	"encoding/json"
	"maps"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
)

// LaunchedAPIContract combines the captured instance operations with the
// selected template's metadata. The template owns per-turn arguments and
// their default values, even when the instance stored only model operations.
func LaunchedAPIContract(raw json.RawMessage, selected *inferenceapi.Contract) (*inferenceapi.Contract, error) {
	var parsed *inferenceapi.Contract
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	if parsed == nil {
		return nil, nil
	}
	if selected != nil {
		mergeSelectedContractMetadata(parsed, selected)
		*parsed = inferenceapi.WithTemplateUserTurnKwargs(*parsed, *selected)
	}
	return parsed, nil
}

func mergeSelectedContractMetadata(dst, selected *inferenceapi.Contract) {
	if dst.ChatContinuousUsageStats == nil && selected.ChatContinuousUsageStats != nil {
		v := *selected.ChatContinuousUsageStats
		dst.ChatContinuousUsageStats = &v
	}
	if dst.HealthEndpoint == "" {
		dst.HealthEndpoint = selected.HealthEndpoint
	}
	if dst.HealthProbe == "" {
		dst.HealthProbe = selected.HealthProbe
	}
	if dst.TokenizerRef == "" {
		dst.TokenizerRef = selected.TokenizerRef
	}
	if len(dst.Routes) == 0 && len(selected.Routes) > 0 {
		dst.Routes = make([]inferenceapi.Route, len(selected.Routes))
		for i, route := range selected.Routes {
			route.Methods = append([]string(nil), route.Methods...)
			dst.Routes[i] = route
		}
	}
	if selected.Metrics != nil {
		if dst.Metrics == nil {
			m := *selected.Metrics
			m.Map = maps.Clone(selected.Metrics.Map)
			dst.Metrics = &m
		} else {
			if dst.Metrics.Endpoint == "" {
				dst.Metrics.Endpoint = selected.Metrics.Endpoint
			}
			if dst.Metrics.Port == "" {
				dst.Metrics.Port = selected.Metrics.Port
			}
			if dst.Metrics.Format == "" {
				dst.Metrics.Format = selected.Metrics.Format
			}
			if dst.Metrics.Inherit == "" {
				dst.Metrics.Inherit = selected.Metrics.Inherit
			}
			if len(dst.Metrics.Map) == 0 && len(selected.Metrics.Map) > 0 {
				dst.Metrics.Map = maps.Clone(selected.Metrics.Map)
			}
		}
	}
	if len(dst.RequestStats) == 0 && len(selected.RequestStats) > 0 {
		dst.RequestStats = maps.Clone(selected.RequestStats)
	}
}
