package app

import (
	"slices"
	"time"
)

// A member that does not lead measures how far its wall clock is from the
// leader's on the probe of its route to the leader, and closes readiness and
// business while the two are too far apart
// (docs/adr/0109-member-serving-state.md, decision 12). Every member compares
// replicated expiry times (sessions, sign-in tickets, tokens, certificates)
// with its own clock; the limit bounds how wrong those comparisons can be.
// The leader puts its clock on its reach answers in
// enrollment.ClusterDiagnosticsClockHeader, the header a diagnostics part
// already carries it in.

const (
	// memberClockWarnAfter is the soft limit: beyond it the member warns and
	// keeps serving. Synchronized hosts agree to milliseconds.
	memberClockWarnAfter = 5 * time.Second
	// memberClockCloseAfter is the hard limit. A sign-in ticket lives
	// accounts.TicketTTL (60 s); it is written by one leader and, after a
	// leader change, compared by the next, so within 30 s a fresh ticket
	// keeps at least half its life. Every other fixed expiry window is
	// larger. Neither limit is stretched by the storage tier: the windows
	// they protect do not grow when storage slows down.
	memberClockCloseAfter = 30 * time.Second
	// memberClockMaxRoundTrip bounds a kept sample's error to half of it,
	// a tenth of the soft limit. It is not stretched by the tier: it bounds
	// the error, and a probe slower than it gives no sample, which the
	// window below then ages out.
	memberClockMaxRoundTrip = time.Second
	// The window is the last memberClockWindow probes of one leader, with
	// or without a sample. A verdict is the median of the samples in it and
	// needs memberClockMinSamples of them, so one outlier or a paused VM
	// does not flip it. A verdict made stands while fewer remain, for at
	// most memberClockForgetAfter probes without a new median (and is also
	// forgotten after that many probes in a row without a sample): a skew
	// that cannot be measured does not refuse business, samples that come
	// and go every other probe (round trips around the gate) are judged
	// again every second probe and keep the verdict, and samples too sparse
	// to judge cannot hold an old verdict that newer samples contradict.
	memberClockWindow      = 5
	memberClockMinSamples  = 3
	memberClockForgetAfter = 3
)

// Levels of a member's clock against the leader's.
const (
	memberClockOK     = "ok"
	memberClockWarn   = "warn"
	memberClockClosed = "closed"
)

// memberClockSample is one probe in the window. When measured it holds this
// member's clock minus the leader's (positive when this member is fast),
// true to within uncertainty; a probe that gave no sample is not measured.
// leaderClock and monoAt record the leader's UTC wall clock and this process's
// local monotonic time at the probe midpoint, anchoring leader time against
// later local wall-clock steps.
type memberClockSample struct {
	offset      time.Duration
	uncertainty time.Duration
	measured    bool
	leaderClock time.Time
	monoAt      time.Time
}

// memberClockSampleOf measures one probe: sent and received are this
// member's clock just before the request and just after the answer's header,
// and header is the answer's enrollment.ClusterDiagnosticsClockHeader
// (RFC 3339 with nanoseconds). The leader read its clock between the two, so
// the true offset is within half the round trip of the midpoint's, the same
// placement a diagnostics collection makes. A probe with no or a malformed
// header, or a round trip of memberClockMaxRoundTrip or more, is no sample.
//
// sent and received carry the monotonic reading of time.Now, so the round
// trip is monotonic: a step of the wall clock during the probe does not
// change it, and only shifts this one sample's offset, which the median
// outvotes. A negative round trip cannot come from such readings and is
// refused only as a guard against an injected clock.
func memberClockSampleOf(sent, received time.Time, header string) (memberClockSample, bool) {
	if header == "" {
		return memberClockSample{}, false
	}
	leaderClock, err := time.Parse(time.RFC3339Nano, header)
	if err != nil || leaderClock.IsZero() {
		return memberClockSample{}, false
	}
	roundTrip := received.Sub(sent)
	if roundTrip < 0 || roundTrip >= memberClockMaxRoundTrip {
		return memberClockSample{}, false
	}
	midpoint := sent.Add(roundTrip / 2)
	return memberClockSample{
		offset:      midpoint.Sub(leaderClock),
		uncertainty: roundTrip / 2,
		measured:    true,
		leaderClock: leaderClock.UTC(),
	}, true
}

// memberClock is the verdict on this member's clock against one leader. A
// value is never changed once published; next returns a new one.
type memberClock struct {
	leader uint64
	// probes is the window: the last memberClockWindow probes of leader.
	probes []memberClockSample
	// level is empty until memberClockMinSamples probes in the window are
	// measured, and again once the verdict is forgotten; offset and
	// uncertainty are the median sample's of the last verdict, and
	// measuredAt is when that median was taken.
	level       string
	offset      time.Duration
	uncertainty time.Duration
	measuredAt  time.Time
	// unjudged counts the probes since the last median. The window cannot
	// tell it: a median was taken on a probe whose window has slid on.
	unjudged int
	// anchorLeader and anchorMono hold the latest measured probe's leader UTC
	// wall clock and local monotonic midpoint so leaderTime never steps
	// backward when this member's wall clock is stepped back while the median
	// window catches up.
	anchorLeader time.Time
	anchorMono   time.Time
}

// next is the verdict after one more probe of leader at at; sample is what
// it measured, if anything. Probes of another leader do not count: a new
// leader is a new reference, so the verdict starts again from nothing and
// the member is open until it is judged. A verdict stands, unchanged, while
// the window holds too few samples to judge again, but only for
// memberClockForgetAfter probes without a new median, or as many in a row
// without a sample; then it is forgotten the same way, and the next one is
// made without the hysteresis of the old.
func (c *memberClock) next(leader uint64, sample memberClockSample, at time.Time) *memberClock {
	out := &memberClock{leader: leader}
	if c != nil && c.leader == leader {
		out.probes = append(out.probes, c.probes...)
		out.level, out.measuredAt = c.level, c.measuredAt
		out.offset, out.uncertainty = c.offset, c.uncertainty
		out.unjudged = c.unjudged
		out.anchorLeader, out.anchorMono = c.anchorLeader, c.anchorMono
	}
	if sample.measured && !sample.leaderClock.IsZero() && !sample.monoAt.IsZero() {
		out.anchorLeader, out.anchorMono = sample.leaderClock, sample.monoAt
	}
	out.probes = append(out.probes, sample)
	if len(out.probes) > memberClockWindow {
		out.probes = out.probes[len(out.probes)-memberClockWindow:]
	}
	measured := make([]memberClockSample, 0, len(out.probes))
	for _, probe := range out.probes {
		if probe.measured {
			measured = append(measured, probe)
		}
	}
	if len(measured) < memberClockMinSamples {
		// Too few to judge: no verdict yet, or the last one stands for a
		// bounded number of probes.
		out.unjudged++
		if out.level != "" && (out.unjudged >= memberClockForgetAfter ||
			unmeasuredRun(out.probes) >= memberClockForgetAfter) {
			out.level, out.offset, out.uncertainty, out.measuredAt = "", 0, 0, time.Time{}
			out.anchorLeader, out.anchorMono = time.Time{}, time.Time{}
		}
		return out
	}
	median := medianMemberClockSample(measured)
	out.offset, out.uncertainty, out.measuredAt, out.unjudged = median.offset, median.uncertainty, at, 0
	out.level = memberClockLevel(out.level, median.offset)
	return out
}

// leaderTime estimates the leader's UTC wall clock from this member's wallNow
// and local monotonic monoNow. Without a standing verdict it returns wallNow
// in UTC unchanged. With a verdict, wallNow - offset maps both fast and slow
// clocks (and VM suspends, where wall time advances while monotonic time
// pauses) into the leader's time frame; when a real-probe anchor is present,
// anchorLeader + max(0, monoNow - anchorMono) forms a monotonic floor so a
// backward wall-clock step cannot extend expired credentials while the median
// window catches up.
func (c *memberClock) leaderTime(wallNow, monoNow time.Time) time.Time {
	utc := wallNow.UTC()
	if c == nil || c.level == "" {
		return utc
	}
	adjusted := utc.Add(-c.offset)
	if !c.anchorLeader.IsZero() && !c.anchorMono.IsZero() && !monoNow.IsZero() {
		elapsed := monoNow.Sub(c.anchorMono)
		if elapsed < 0 {
			elapsed = 0
		}
		if floor := c.anchorLeader.Add(elapsed); floor.After(adjusted) {
			adjusted = floor
		}
	}
	return adjusted
}

// unmeasuredRun is how many of the latest probes in a row gave no sample.
func unmeasuredRun(probes []memberClockSample) int {
	run := 0
	for i := len(probes) - 1; i >= 0 && !probes[i].measured; i-- {
		run++
	}
	return run
}

// closed reports that the member refuses business for its clock.
func (c *memberClock) closed() bool {
	return c != nil && c.level == memberClockClosed
}

// memberClockLevel is the level for offset given the previous level: closed
// beyond the hard limit, and once closed until the offset is back within the
// soft limit, so a clock corrected only part way stays closed.
func memberClockLevel(previous string, offset time.Duration) string {
	magnitude := offset.Abs()
	switch {
	case magnitude > memberClockCloseAfter, previous == memberClockClosed && magnitude > memberClockWarnAfter:
		return memberClockClosed
	case magnitude > memberClockWarnAfter:
		return memberClockWarn
	default:
		return memberClockOK
	}
}

// medianMemberClockSample is the sample with the median offset; of an even
// count, the lower middle one.
func medianMemberClockSample(samples []memberClockSample) memberClockSample {
	sorted := slices.Clone(samples)
	slices.SortFunc(sorted, func(a, b memberClockSample) int {
		switch {
		case a.offset < b.offset:
			return -1
		case a.offset > b.offset:
			return 1
		}
		return 0
	})
	return sorted[(len(sorted)-1)/2]
}
