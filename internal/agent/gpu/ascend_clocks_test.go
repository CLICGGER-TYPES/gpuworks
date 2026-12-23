package gpu

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Same table and common fields as TestAscendCollectorClock. A slow supplementary
// read must not re-date the whole table or hold the driver's slot after returning.
func TestAscendCollectorClockIsolation(t *testing.T) {
	queryTimings(t, 5*time.Second, 8*time.Second, 10*time.Minute)
	fakeCLI(t, "npu-smi", `case "$*" in
	"info") cat testdata/npu-smi-info-950dt.txt;;
	"info -m") cat testdata/npu-smi-info-m-950dt.txt;;
	"info -t common -i 0") sleep 3; echo "NPU ID : 0"; echo "Aicore curFreq(MHZ) : 100";;
	"info -t common -i 1") echo "NPU ID : 1"; echo "Aicore curFreq(MHZ) : 100";;
	*) exit 1;;
	esac`)
	p := &AscendProber{infoTTL: time.Minute}
	if _, err := p.Metrics(t.Context()); err != nil {
		t.Fatal(err)
	}
	// A prior slow driver query has a valid but four-minute-old clock.
	old := time.Now().Add(-4 * time.Minute)
	vendorQueries.Lock()
	vendorQueries.binaries["npu-smi"].outwaited = true
	vendorQueries.byKey[strings.Join([]string{"npu-smi", "info", "-t", "common", "-i", "0"}, "\x00")] = &vendorQuery{
		okOut: "NPU ID : 0\nAicore curFreq(MHZ) : 200", okAt: old, okBegan: old,
	}
	vendorQueries.Unlock()
	ctx, times := WithResultTime(t.Context())
	fresh := time.Now().Add(-time.Second)
	RecordResultTime(ctx, fresh)
	ms, err := CollectMetrics(ctx, p)
	if err != nil || len(ms) != 8 {
		t.Fatalf("base metrics: %d, %v", len(ms), err)
	}
	if !times.Oldest().Equal(fresh) {
		t.Error("optional clock changed the base sample time")
	}
	if _, ok := ms[0].Values["gpuworks_gpu_sm_clock_mhz"]; ok {
		t.Error("returned a cached clock after timeout")
	}
	vendorQueries.Lock()
	busy := len(vendorQueries.binaries["npu-smi"].slot) != 0
	vendorQueries.Unlock()
	if busy {
		t.Fatal("optional read still occupies the driver")
	}
	// The next sample starts with card 1. Do not reuse the failed first
	// read or let it prevent a fresh result on another card.
	next, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	ms, err = CollectMetrics(next, p)
	if err != nil || len(ms) != 8 || ms[1].Values["gpuworks_gpu_sm_clock_mhz"] != 100 {
		t.Fatalf("no fresh answer after timeout: %d, %v", len(ms), err)
	}
}

func TestAscendCollectorRotatesLimitedReads(t *testing.T) {
	table := readNPUFixture(t, "npu-smi-info-950dt.txt")
	mapping := readNPUFixture(t, "npu-smi-info-m-950dt.txt")
	var cancel context.CancelFunc
	p := &AscendProber{runner: func(_ context.Context, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "info":
			return table, nil
		case "info -m":
			return mapping, nil
		}
		// Simulate a budget that allows exactly one answer per sample.
		cancel()
		return "NPU ID : " + args[4] + "\nAicore curFreq(MHZ) : 100", nil
	}}
	seen := map[int]bool{}
	for range 8 {
		var ctx context.Context
		ctx, cancel = context.WithCancel(t.Context())
		ms, err := CollectMetrics(ctx, p)
		cancel()
		if err != nil || len(ms) != 8 {
			t.Fatalf("base metrics: %d, %v", len(ms), err)
		}
		for _, m := range ms {
			if m.Values["gpuworks_gpu_sm_clock_mhz"] == 100 {
				seen[m.Index] = true
			}
		}
	}
	if len(seen) != 8 {
		t.Fatalf("clocks never reached all cards: %v", seen)
	}
}
