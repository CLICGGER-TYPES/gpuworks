package gpu

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestAMD395MetricsWaitForPublishedMemorySourceSwitch(t *testing.T) {
	const (
		carveoutTotal = 64 << 30
		gttTotal      = 112 << 30
		vramUsed      = 1 << 20
		gttUsed       = 12 << 20
		bankPath      = "/sys/class/kfd/kfd/topology/nodes/1/mem_banks/0/properties"
		totalMetric   = "gpuworks_gpu_memory_total_bytes"
		usedMetric    = "gpuworks_gpu_memory_used_bytes"
	)
	ctx := context.Background()
	p, files := amd395UMAFixture()
	now := time.Unix(100, 0)
	p.clockNow = func() time.Time { return now }
	files[umaDevicePath+"/uma/carveout"] = "7"
	files[umaDevicePath+"/mem_info_vram_total"] = fmt.Sprint(carveoutTotal)
	files[bankPath] = fmt.Sprintf("heap_type 1\nsize_in_bytes %d\n", carveoutTotal)

	initial, err := p.Probe(ctx)
	if err != nil || len(initial) != 1 || !initial[0].Healthy || initial[0].MemoryTotalBytes != carveoutTotal {
		t.Fatalf("initial VRAM inventory = %+v, err = %v", initial, err)
	}
	assertMetrics := func(phase string, want map[string]float64) {
		t.Helper()
		metrics, err := p.Metrics(ctx)
		if err != nil || len(metrics) != 1 || metrics[0].UUID != initial[0].UUID {
			t.Fatalf("%s: Metrics = %+v, err = %v", phase, metrics, err)
		}
		for _, key := range []string{totalMetric, usedMetric} {
			gotValue, gotOK := metrics[0].Values[key]
			wantValue, wantOK := want[key]
			if gotOK != wantOK || gotValue != wantValue {
				t.Fatalf("%s: %s = (%v, %t), want (%v, %t)", phase, key, gotValue, gotOK, wantValue, wantOK)
			}
		}
	}
	assertMetrics("published VRAM", map[string]float64{totalMetric: carveoutTotal, usedMetric: vramUsed})

	// The same card now exports the public bank through GTT. Keep the old
	// VRAM usage readable so a stale counter cannot look like missing data.
	files[umaDevicePath+"/uma/carveout"] = "0"
	files[umaDevicePath+"/mem_info_vram_total"] = fmt.Sprint(512 << 20)
	files[umaDevicePath+"/mem_info_gtt_total"] = fmt.Sprint(gttTotal)
	files[umaDevicePath+"/mem_info_gtt_used"] = fmt.Sprint(gttUsed)
	files[bankPath] = fmt.Sprintf("heap_type 1\nsize_in_bytes %d\n", gttTotal)
	now = now.Add(10 * time.Second)
	assertMetrics("cached VRAM invalidated", nil)

	now = now.Add(amdMetricInventoryTTL)
	assertMetrics("refreshed GTT before inventory publication", map[string]float64{totalMetric: gttTotal})
	updated, err := p.Probe(ctx)
	if err != nil || len(updated) != 1 || !updated[0].Healthy || updated[0].UUID != initial[0].UUID || updated[0].MemoryTotalBytes != gttTotal {
		t.Fatalf("updated GTT inventory = %+v, err = %v", updated, err)
	}
	assertMetrics("published GTT", map[string]float64{totalMetric: gttTotal, usedMetric: gttUsed})
}
