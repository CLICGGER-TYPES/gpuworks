package materials

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// ReproofInterval is the retry interval of the standard tier, and
// the pace of the material work that waits on the proof (replication passes,
// warm batches, the join's hedged peer reads, the spread of first proofs).
const ReproofInterval = 2 * time.Second

// entryReadinessCheck is the reference entry's health check of /api/v1/readyz on a
// tier, as the operations documentation gives it.
type entryReadinessCheck struct {
	inter   time.Duration
	fall    int
	timeout time.Duration
}

// ProofTiming is the timing of a member's material proof on one
// storage tier (ADR 0109 decision 10). It has two inputs, how slow a routine
// renewal may be and the entry's check; everything else follows from them.
type ProofTiming struct {
	// slowRenewal (S) is the longest a routine renewal takes on the tier,
	// whether it succeeds or ends without an answer.
	slowRenewal time.Duration
	// interval (I) paces the retry after an attempt that did not succeed.
	interval time.Duration
	// entry is the reference entry's check of readyz on the tier.
	entry entryReadinessCheck
}

// ProofTimingFor is the timing a member of a cluster on tier runs.
//
// standard: synchronous writes do not stall for the tier's 150 ms step-down
// time, so a renewal (a few commits and one round of peer grants) stays
// within 1.5 s; that is what the earlier fixed reserve of two grant timeouts
// meant (the retry interval plus one three-second proof).
//
// slow-storage: on shared slow storage a routine renewal takes 1-3 s and one
// replicated log write 0.5-3.9 s (measured on the soak cluster); an attempt
// whose membership grant takes longer than the grant timeout has already
// failed, so S is the grant timeout. The grant timeout is not stretched, so
// neither is S. readyz answers without reading anything (ADR 0109 decision
// 14), so the check waits 2 s on every tier; the business read it reports on
// runs in the background, bounded by S, and the entry takes a member out on
// the third failed check, not the second, so that one storage stall does not.
//
// The retry interval follows the election: a failed renewal mostly met a
// leader change or a stall, which two seconds outlast on slow-storage's
// latency and below, and which a slower latency lengthens in proportion.
func ProofTimingFor(tier storagetier.Tier) ProofTiming {
	timing := ProofTiming{
		slowRenewal: 1500 * time.Millisecond,
		interval:    tier.Stretch(ReproofInterval),
		entry:       entryReadinessCheck{inter: 2 * time.Second, fall: 2, timeout: 2 * time.Second},
	}
	if tier.Base() == storagetier.SlowStorage {
		timing.slowRenewal = materialmodel.ClusterMembershipGrantTimeout
		timing.entry = entryReadinessCheck{inter: 2 * time.Second, fall: 3, timeout: 2 * time.Second}
	}
	return timing
}

// margin (M) is how much proof lifetime a member must have left to answer
// readyz 200: the time the entry needs to take it out once readyz answers
// 503, which it does at once, plus a second for timers and clocks. It decides
// only whether the entry should keep choosing this member; business admission
// looks at the proof's validity alone, so a member inside the margin is one
// that is about to stop admitting.
func (t ProofTiming) margin() time.Duration {
	return time.Duration(t.entry.fall)*t.entry.inter + time.Second
}

// readBound is how long the background business read readyz reports on may
// take (ADR 0109 decision 14): S, the longest a routine renewal takes, which
// is as long as one slow commit on the tier. A read slower than that makes
// readyz answer 503 request_deadline; one that is merely slow does not, so a
// slow commit on shared storage does not take every member out at once.
func (t ProofTiming) readBound() time.Duration {
	return t.slowRenewal
}

// reserve is the proof lifetime left when a renewal starts: one renewal as
// slow as S ends without success, the retry interval passes, a second renewal
// as slow as S succeeds, and the margin is still left.
func (t ProofTiming) reserve() time.Duration {
	return 2*t.slowRenewal + t.interval + t.margin()
}

// cadence (R) is the time from the start of one renewal to the start of the
// next while renewals succeed: no shorter than a grant timeout, so an idle
// member writes no more often than one grant per that time, and no shorter
// than two slow renewals, so renewals occupy at most half of the time on
// shared slow storage. Being at least S, a renewal as slow as S still leaves
// the next one the whole reserve.
func (t ProofTiming) cadence() time.Duration {
	return max(materialmodel.ClusterMembershipGrantTimeout, 2*t.slowRenewal)
}

// window (W) is a proof's lifetime, counted from its start. A proof that
// exceeds it is discarded instead of stretching the age of what it read.
func (t ProofTiming) window() time.Duration {
	return t.reserve() + t.cadence()
}

// unconfirmedLimit bounds how long a member keeps admitting requests on
// renewals that got no answer. A renewal that only ran out of time is not a
// refusal and extends admission, which is what carries a member through a
// storage stall; without a bound a member whose every renewal times out would
// answer forever from a view nothing confirms. Past the bound the member
// closes until a renewal succeeds.
func (t ProofTiming) unconfirmedLimit() time.Duration {
	return 4 * t.window()
}

// readyAt is the readiness rule of a proof valid until validUntil: at least
// the margin of its lifetime is left at now. A member's snapshot can carry
// validUntil and answer readyz from it alone.
func (t ProofTiming) readyAt(validUntil, now time.Time) bool {
	return proofRemains(validUntil, now, t.margin())
}

// proofRemains reports whether a proof valid until validUntil still has at
// least need of its lifetime left at now. A zero validUntil is no proof.
func proofRemains(validUntil, now time.Time, need time.Duration) bool {
	return !validUntil.IsZero() && !now.Add(need).After(validUntil)
}
