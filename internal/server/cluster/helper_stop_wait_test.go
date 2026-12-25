package cluster

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// The helper's stop wait is today's 15 s on the standard and the
// slow-storage tier and grows with a slower tier's latency (ADR 0112,
// decision 10).
func TestHelperStopWaitFollowsTheStorageTier(t *testing.T) {
	for tier, want := range map[storagetier.Tier]time.Duration{
		"":                      15 * time.Second,
		storagetier.Standard:    15 * time.Second,
		storagetier.SlowStorage: 15 * time.Second,
		"slow-storage@50ms":     15 * time.Second,
		"slow-storage@100ms":    30 * time.Second,
		"slow-storage@160ms":    48 * time.Second,
		"slow-storage@200ms":    60 * time.Second,
		"slow-storage@123ms":    36900 * time.Millisecond,
		"standard@20ms":         15 * time.Second,
		"not-a-tier@1000ms":     15 * time.Second,
	} {
		if got := HelperStopWait(tier); got != want {
			t.Errorf("HelperStopWait(%q) = %s, want %s", tier, got, want)
		}
	}
}

// A node's stop wait follows the configuration's own tier, then the
// process's, then standard, the same order as the node's timing.
func TestDatabaseConfigStopWaitFollowsTheNodesTier(t *testing.T) {
	previous := processStorageTier.Load()
	t.Cleanup(func() { processStorageTier.Store(previous) })
	for _, tc := range []struct {
		process, own storagetier.Tier
		want         time.Duration
	}{
		{"", "", 15 * time.Second},
		{"", "slow-storage@200ms", 60 * time.Second},
		{"slow-storage@100ms", "", 30 * time.Second},
		{"slow-storage@100ms", "slow-storage@200ms", 60 * time.Second},
		{"slow-storage@200ms", storagetier.Standard, 15 * time.Second},
	} {
		if tc.process == "" {
			processStorageTier.Store(nil)
		} else {
			UseStorageTier(tc.process)
		}
		if got := (DatabaseConfig{StorageTier: tc.own}).stopWait(); got != tc.want {
			t.Errorf("process %q, own %q: stop wait %s, want %s", tc.process, tc.own, got, tc.want)
		}
	}
}
