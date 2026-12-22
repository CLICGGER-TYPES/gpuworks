package gpu

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// TelemetryMetrics supplements the card table on devices whose Bus-Id is
// explicitly NA. The common query addresses a whole NPU; never attribute a
// board-wide clock to one of several chips. Use the CLI ID even when the
// device index has been remapped for passthrough.
func (p *AscendProber) TelemetryMetrics(ctx context.Context) ([]Metric, error) {
	chips, err := p.chips(ctx)
	if err != nil {
		return nil, err
	}
	metrics := parseAscendMetricsFromChips(chips)
	counts := make(map[int]int)
	byIndex := make(map[int]int)
	for _, c := range chips {
		counts[c.npu]++
		_, continuation, _ := strings.Cut(c.row, "\n")
		cells := strings.Split(strings.TrimSuffix(strings.TrimSpace(continuation), "|"), "|")
		if len(cells) >= 3 && strings.TrimSpace(cells[len(cells)-2]) == "NA" {
			byIndex[c.gpu.Index] = c.npu
		}
	}
	// Limit optional per-card reads to one second for the whole sample.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for _, m := range metrics {
		if ctx.Err() != nil {
			break
		}
		id, ok := byIndex[m.Index]
		if !ok || counts[id] != 1 {
			continue
		}
		out, err := p.command(ctx, "info", "-t", "common", "-i", strconv.Itoa(id))
		if err == nil {
			if mhz, ok := ascendCurrentClock(out, id); ok {
				m.Values["gpuworks_gpu_sm_clock_mhz"] = float64(mhz)
			}
		}
	}
	return metrics, nil
}

// Aicore Freq is not labelled as a maximum. Only publish the measured clock.
func ascendCurrentClock(out string, npu int) (int, bool) {
	found, mhz := false, -1
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "NPU ID":
			if found || strings.TrimSpace(value) != strconv.Itoa(npu) {
				return 0, false
			}
			found = true
		case "Aicore curFreq(MHZ)":
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 || mhz >= 0 {
				return 0, false
			}
			mhz = n
		}
	}
	return mhz, found && mhz >= 0
}
