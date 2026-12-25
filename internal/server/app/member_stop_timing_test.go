package app

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// The stop bounds of a cluster member on each tier (ADR 0112, decision 10):
// standard and slow-storage keep decision 4's values; a slower tier
// stretches the steps that wait for storage, never the outer HTTP shutdown.
func TestMemberStopBoundsFollowTheStorageTier(t *testing.T) {
	for _, tc := range []struct {
		tier                 storagetier.Tier
		business, step, unit time.Duration
	}{
		{"", 10 * time.Second, 5 * time.Second, 30 * time.Second},
		{storagetier.Standard, 10 * time.Second, 5 * time.Second, 30 * time.Second},
		{storagetier.SlowStorage, 10 * time.Second, 5 * time.Second, 30 * time.Second},
		{"slow-storage@100ms", 15 * time.Second, 10 * time.Second, 55 * time.Second},
		{"slow-storage@160ms", 21 * time.Second, 16 * time.Second, 85 * time.Second},
		{"slow-storage@200ms", 25 * time.Second, 20 * time.Second, 105 * time.Second},
		// 5 s + 2 × 12.3 s + 36.9 s = 66.5 s, rounded up to whole seconds.
		{"slow-storage@123ms", 17300 * time.Millisecond, 12300 * time.Millisecond, 67 * time.Second},
	} {
		if got := memberBusinessStopTimeoutFor(tc.tier); got != tc.business {
			t.Errorf("%q: business generation's stop bound %s, want %s", tc.tier, got, tc.business)
		}
		if got := memberStopStep(tc.tier); got != tc.step {
			t.Errorf("%q: confirmation and access listener stop bound %s, want %s", tc.tier, got, tc.step)
		}
		if got := MemberStopTimeout(tc.tier); got != tc.unit {
			t.Errorf("%q: whole server's stop bound %s, want %s", tc.tier, got, tc.unit)
		}
		if got := MemberStopTimeout(tc.tier); got%time.Second != 0 {
			t.Errorf("%q: whole server's stop bound %s is not whole seconds", tc.tier, got)
		}
	}
}

// The outer HTTP shutdown depends on clients and the network, so it keeps its
// 5 s on every tier, inside the business generation's bound (ADR 0112,
// decision 10).
func TestMemberStopBoundsThatDoNotScale(t *testing.T) {
	if memberHTTPShutdownTimeout != 5*time.Second || memberStopStepBound != 5*time.Second {
		t.Fatalf("outer HTTP shutdown %s, step bound %s; want 5s each", memberHTTPShutdownTimeout, memberStopStepBound)
	}
	for _, tier := range []storagetier.Tier{storagetier.Standard, "slow-storage@200ms"} {
		if got := memberBusinessStopTimeoutFor(tier) - memberStopStep(tier); got != memberHTTPShutdownTimeout {
			t.Errorf("%q: the business bound's part before the wind-down is %s, want the outer HTTP shutdown's %s", tier, got, memberHTTPShutdownTimeout)
		}
	}
}
