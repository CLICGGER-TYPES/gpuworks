package materials

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The numbers ADR 0109 decision 10 tabulates, derived per tier, with the
// check timeout and read bound of decision 14.
func TestMaterialProofTimingPerTier(t *testing.T) {
	for _, tc := range []struct {
		tier                                                         storagetier.Tier
		slow, interval, margin, reserve, cadence, window, unanswered time.Duration
		fall                                                         int
		checkTimeout                                                 time.Duration
	}{
		{storagetier.Standard, 1500 * time.Millisecond, 2 * time.Second, 5 * time.Second, 10 * time.Second, 5 * time.Second, 15 * time.Second, 60 * time.Second, 2, 2 * time.Second},
		{storagetier.SlowStorage, 5 * time.Second, 2 * time.Second, 7 * time.Second, 19 * time.Second, 10 * time.Second, 29 * time.Second, 116 * time.Second, 3, 2 * time.Second},
		{"slow-storage@30ms", 5 * time.Second, 2 * time.Second, 7 * time.Second, 19 * time.Second, 10 * time.Second, 29 * time.Second, 116 * time.Second, 3, 2 * time.Second},
		{"slow-storage@100ms", 5 * time.Second, 4 * time.Second, 7 * time.Second, 21 * time.Second, 10 * time.Second, 31 * time.Second, 124 * time.Second, 3, 2 * time.Second},
		{"slow-storage@200ms", 5 * time.Second, 8 * time.Second, 7 * time.Second, 25 * time.Second, 10 * time.Second, 35 * time.Second, 140 * time.Second, 3, 2 * time.Second},
	} {
		t.Run(string(tc.tier), func(t *testing.T) {
			tier, err := storagetier.Parse(string(tc.tier))
			if err != nil {
				t.Fatal(err)
			}
			got := ProofTimingFor(tier)
			if got.slowRenewal != tc.slow || got.interval != tc.interval || got.margin() != tc.margin || got.reserve() != tc.reserve ||
				got.cadence() != tc.cadence || got.window() != tc.window || got.unconfirmedLimit() != tc.unanswered ||
				got.entry.fall != tc.fall || got.entry.timeout != tc.checkTimeout || got.entry.inter != 2*time.Second ||
				got.readBound() != tc.slow {
				t.Fatalf("timing %+v: margin %s reserve %s cadence %s window %s unanswered %s", got, got.margin(), got.reserve(), got.cadence(), got.window(), got.unconfirmedLimit())
			}
		})
	}
}

// The relations the derivation promises, on every tier a member can run.
func TestMaterialProofTimingRelations(t *testing.T) {
	tiers := []storagetier.Tier{storagetier.Standard, storagetier.SlowStorage}
	for latency := storagetier.MinLatency; latency <= storagetier.MaxLatency; latency += 10 * time.Millisecond {
		tier, err := storagetier.SlowStorage.WithLatency(latency)
		if err != nil {
			t.Fatal(err)
		}
		tiers = append(tiers, tier)
	}
	for _, tier := range tiers {
		timing := ProofTimingFor(tier)
		// A failed renewal as slow as S, the retry interval and a second
		// renewal as slow as S still leave the margin.
		if timing.reserve()-(2*timing.slowRenewal+timing.interval) != timing.margin() {
			t.Errorf("%s: reserve %s does not cover two slow renewals and a retry before the margin %s", tier, timing.reserve(), timing.margin())
		}
		// A successful renewal as slow as S leaves the next one its reserve.
		if timing.cadence() < timing.slowRenewal || timing.window()-timing.cadence() != timing.reserve() {
			t.Errorf("%s: cadence %s window %s reserve %s", tier, timing.cadence(), timing.window(), timing.reserve())
		}
		// readyz reads nothing to answer, so the check is 2 s on every tier;
		// the background read it reports on is allowed one slow renewal.
		if timing.entry.timeout != 2*time.Second || timing.readBound() != timing.slowRenewal {
			t.Errorf("%s: check timeout %s, read bound %s", tier, timing.entry.timeout, timing.readBound())
		}
		// The entry takes a member out before its business closes.
		if taken := time.Duration(timing.entry.fall) * timing.entry.inter; taken > timing.margin()-time.Second {
			t.Errorf("%s: the entry needs %s, the margin is %s", tier, taken, timing.margin())
		}
		// The retry follows the election: it outlasts the grant's own retry.
		if timing.interval < tier.GrantRetryNeed() {
			t.Errorf("%s: retry interval %s is shorter than an election and a commit (%s)", tier, timing.interval, tier.GrantRetryNeed())
		}
		// A routine renewal is never allowed longer than its grant.
		if timing.slowRenewal > store.ClusterMembershipGrantTimeout || timing.cadence() < store.ClusterMembershipGrantTimeout {
			t.Errorf("%s: slow renewal %s cadence %s against the grant timeout", tier, timing.slowRenewal, timing.cadence())
		}
	}
	// The standard tier keeps the window and margin it always had: ten
	// seconds plus a grant timeout, and one grant timeout of margin.
	standard := ProofTimingFor(storagetier.Standard)
	if standard.window() != 10*time.Second+store.ClusterMembershipGrantTimeout || standard.margin() != store.ClusterMembershipGrantTimeout ||
		standard.reserve() != 2*store.ClusterMembershipGrantTimeout {
		t.Fatalf("standard window %s margin %s reserve %s", standard.window(), standard.margin(), standard.reserve())
	}
}

func TestMaterialProofReadyAt(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name       string
		validUntil time.Time
		want       bool
	}{
		{"no proof", time.Time{}, false},
		{"expired", now.Add(-time.Second), false},
		{"inside the margin", now.Add(timing.margin() - time.Nanosecond), false},
		{"exactly the margin", now.Add(timing.margin()), true},
		{"plenty", now.Add(timing.window()), true},
	} {
		if got := timing.readyAt(tc.validUntil, now); got != tc.want {
			t.Errorf("%s: readyAt=%v want %v", tc.name, got, tc.want)
		}
	}
}
