package api

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

func monitorMetricOptions(catalog []dto.MonitorMetricSeries, metric string) (string, bool) {
	names := make([]string, 0, len(catalog))
	for _, entry := range catalog {
		if entry.Series == metric {
			return "", true
		}
		if entry.Series != "" {
			names = append(names, entry.Series)
		}
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ", "), false
}
