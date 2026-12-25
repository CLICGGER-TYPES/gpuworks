package app

import (
	"testing"
	"time"
)

// feedMemberClock gives the verdict the offsets in order against leader and
// returns the result.
func feedMemberClock(t *testing.T, c *memberClock, leader uint64, offsets ...time.Duration) *memberClock {
	t.Helper()
	at := time.Unix(1_800_000_000, 0).UTC()
	for _, offset := range offsets {
		c = c.next(leader, memberClockSample{offset: offset, uncertainty: 3 * time.Millisecond, measured: true}, at)
	}
	return c
}

func repeatOffset(offset time.Duration, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = offset
	}
	return out
}

// Decision 12: closed beyond 30 s, still closed at 10 s once closed, open
// again only at 5 s or less; from ok, 10 s is a warning only.
func TestMemberClockHysteresisClosesAboveHardLimitAndReopensWithinSoft(t *testing.T) {
	c := feedMemberClock(t, nil, 1, repeatOffset(31*time.Second, 3)...)
	if !c.closed() || c.level != memberClockClosed {
		t.Fatalf("31 s: level %q, want closed", c.level)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 5)...)
	if !c.closed() || c.offset != 10*time.Second {
		t.Fatalf("corrected part way to 10 s: level %q offset %v, want closed at 10s", c.level, c.offset)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(5*time.Second, 3)...)
	if c.closed() || c.level != memberClockOK {
		t.Fatalf("5 s after closed: level %q, want ok", c.level)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 3)...)
	if c.closed() || c.level != memberClockWarn {
		t.Fatalf("10 s from ok: level %q, want warn", c.level)
	}
	// Slow by as much as fast closes the same way.
	if c := feedMemberClock(t, nil, 1, repeatOffset(-31*time.Second, 3)...); !c.closed() {
		t.Fatalf("-31 s: level %q, want closed", c.level)
	}
	// Exactly at the hard limit is not beyond it.
	if c := feedMemberClock(t, nil, 1, repeatOffset(30*time.Second, 3)...); c.level != memberClockWarn {
		t.Fatalf("30 s: level %q, want warn", c.level)
	}
}

func TestMemberClockLevelEdges(t *testing.T) {
	for _, tc := range []struct {
		previous string
		offset   time.Duration
		want     string
	}{
		{"", 5 * time.Second, memberClockOK},
		{"", 5*time.Second + time.Millisecond, memberClockWarn},
		{memberClockOK, 30*time.Second + time.Millisecond, memberClockClosed},
		{memberClockWarn, 29 * time.Second, memberClockWarn},
		{memberClockClosed, 5*time.Second + time.Millisecond, memberClockClosed},
		{memberClockClosed, -5 * time.Second, memberClockOK},
	} {
		if got := memberClockLevel(tc.previous, tc.offset); got != tc.want {
			t.Errorf("memberClockLevel(%q, %v) = %q, want %q", tc.previous, tc.offset, got, tc.want)
		}
	}
}

// No verdict before 3 samples; then the median of the last 5, so one outlier
// does not close the member and an old sample leaves the window.
func TestMemberClockMedianNeedsMinimumSamples(t *testing.T) {
	c := feedMemberClock(t, nil, 1, 40*time.Second, 40*time.Second)
	if c.level != "" || c.closed() {
		t.Fatalf("2 samples: level %q, want no verdict", c.level)
	}
	c = feedMemberClock(t, c, 1, 40*time.Second)
	if !c.closed() {
		t.Fatalf("3 samples at 40 s: level %q, want closed", c.level)
	}

	// One outlier among five is outvoted.
	c = feedMemberClock(t, nil, 1, time.Second, 2*time.Second, 120*time.Second, time.Second, 2*time.Second)
	if c.closed() || c.offset != 2*time.Second || c.level != memberClockOK {
		t.Fatalf("outlier: level %q offset %v, want ok at 2s", c.level, c.offset)
	}
	if len(c.probes) != memberClockWindow {
		t.Fatalf("window holds %d probes, want %d", len(c.probes), memberClockWindow)
	}
	// The window slides: three more samples push the outlier and the first
	// two out, and three large ones of the last five are a majority.
	c = feedMemberClock(t, c, 1, 50*time.Second, 50*time.Second, 50*time.Second)
	if !c.closed() || c.offset != 50*time.Second {
		t.Fatalf("3 of last 5 at 50 s: level %q offset %v, want closed at 50s", c.level, c.offset)
	}

	// Of four, the lower middle.
	got := medianMemberClockSample([]memberClockSample{{offset: 4}, {offset: 1}, {offset: 3}, {offset: 2}})
	if got.offset != 2 {
		t.Fatalf("median of 1..4 = %v, want 2", got.offset)
	}
}

// A new leader is a new reference: the verdict against the old one is gone.
func TestMemberClockLeaderChangeStartsAgain(t *testing.T) {
	c := feedMemberClock(t, nil, 1, repeatOffset(40*time.Second, 3)...)
	if !c.closed() {
		t.Fatalf("level %q, want closed", c.level)
	}
	c = feedMemberClock(t, c, 2, 40*time.Second)
	if c.closed() || c.level != "" || c.leader != 2 || len(c.probes) != 1 {
		t.Fatalf("after leader change: leader %d level %q probes %d, want leader 2, no verdict, 1 probe", c.leader, c.level, len(c.probes))
	}
}

// Only probes with a round trip under 1 s and a well-formed leader clock
// (RFC 3339 with nanoseconds, as a diagnostics part carries it) are samples;
// the offset is from the midpoint, the uncertainty half the trip.
func TestMemberClockSampleRoundTripGate(t *testing.T) {
	sent := time.UnixMilli(1_800_000_000_000)
	leaderAt := sent.Add(-40*time.Second + 250*time.Microsecond) // this member is about 40 s fast
	header := leaderAt.UTC().Format(time.RFC3339Nano)

	sample, ok := memberClockSampleOf(sent, sent.Add(200*time.Millisecond), header)
	if !ok || !sample.measured {
		t.Fatal("200 ms round trip: no sample")
	}
	if want := 40*time.Second + 100*time.Millisecond - 250*time.Microsecond; sample.offset != want {
		t.Fatalf("offset %v, want %v (sub-millisecond precision kept)", sample.offset, want)
	}
	if sample.uncertainty != 100*time.Millisecond {
		t.Fatalf("uncertainty %v, want 100ms", sample.uncertainty)
	}
	if _, ok := memberClockSampleOf(sent, sent.Add(999*time.Millisecond), header); !ok {
		t.Fatal("999 ms round trip: no sample, want one")
	}
	for name, tc := range map[string]struct {
		received time.Time
		header   string
	}{
		"1 s round trip":    {sent.Add(time.Second), header},
		"3 s round trip":    {sent.Add(3 * time.Second), header},
		"negative trip":     {sent.Add(-time.Millisecond), header},
		"no header":         {sent.Add(time.Millisecond), ""},
		"unix milliseconds": {sent.Add(time.Millisecond), "1799999960000"},
		"malformed header":  {sent.Add(time.Millisecond), "12:00"},
		"zero leader clock": {sent.Add(time.Millisecond), time.Time{}.Format(time.RFC3339Nano)},
		"no time zone":      {sent.Add(time.Millisecond), "2027-01-15 08:00:00"},
	} {
		if sample, ok := memberClockSampleOf(sent, tc.received, tc.header); ok || sample.measured {
			t.Errorf("%s: sample %+v, want none", name, sample)
		}
	}
}

// Decision 12's window: a probe without a sample still takes its place.
// A closed verdict survives two such probes (three samples of the last five
// remain) and is forgotten on the third, so a skew that is no longer
// measured does not keep the member closed; judging again needs three new
// samples and starts without the old hysteresis.
func TestMemberClockForgetsAVerdictItCannotMeasure(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	c := feedMemberClock(t, nil, 1, repeatOffset(40*time.Second, 3)...)
	miss := memberClockSample{}
	for i := 1; i <= 2; i++ {
		probed := at.Add(time.Duration(i) * time.Minute)
		c = c.next(1, miss, probed)
		if !c.closed() || c.offset != 40*time.Second {
			t.Fatalf("after %d probes without a sample: level %q offset %v, want closed at 40s", i, c.level, c.offset)
		}
		// The three samples are still in the window: the median is taken
		// again, and measured_at is when.
		if !c.measuredAt.Equal(probed) {
			t.Fatalf("after %d probes without a sample: measured_at %v, want %v (the median taken again)", i, c.measuredAt, probed)
		}
	}
	c = c.next(1, miss, at.Add(3*time.Minute))
	if c.closed() || c.level != "" || c.offset != 0 {
		t.Fatalf("after 3 probes without a sample: level %q offset %v, want no verdict", c.level, c.offset)
	}
	// Two new samples are not enough: the window holds two of five.
	c = feedMemberClock(t, c, 1, 40*time.Second, 40*time.Second)
	if c.level != "" {
		t.Fatalf("2 new samples after forgetting: level %q, want no verdict", c.level)
	}
	c = feedMemberClock(t, c, 1, 40*time.Second)
	if !c.closed() {
		t.Fatalf("3 new samples at 40 s: level %q, want closed", c.level)
	}
	// Forgotten at 10 s, judged again at 10 s: a warning, not the old
	// closed verdict's hysteresis.
	c = feedMemberClock(t, nil, 1, repeatOffset(40*time.Second, 3)...)
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 5)...)
	if !c.closed() {
		t.Fatalf("corrected part way: level %q, want closed", c.level)
	}
	for range 3 {
		c = c.next(1, miss, at)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 3)...)
	if c.level != memberClockWarn {
		t.Fatalf("10 s judged afresh after forgetting: level %q, want warn", c.level)
	}
}

// Decision 12's two thresholds: a verdict is made on 3 samples among the
// last 5 probes but forgotten only after 3 probes in a row without one.
// Samples that come and go every other probe (round trips around the 1 s
// gate) keep 2 or 3 of the last 5 and never 3 misses in a row, so a clock
// 111 s ahead closes once and stays closed instead of flapping with the
// count.
func TestMemberClockKeepsAVerdictWhileSamplesComeAndGo(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	ahead := memberClockSample{offset: 111 * time.Second, uncertainty: 400 * time.Millisecond, measured: true}
	var c *memberClock
	var levels []string
	changes := 0
	for i := range 12 {
		previous := ""
		if c != nil {
			previous = c.level
		}
		sample := memberClockSample{}
		if i%2 == 0 {
			sample = ahead
		}
		c = c.next(1, sample, at.Add(time.Duration(i)*2*time.Second))
		levels = append(levels, c.level)
		if c.level != previous {
			changes++
		}
	}
	if changes != 1 || !c.closed() || c.offset != 111*time.Second {
		t.Fatalf("levels over 12 alternating probes %q (%d changes), offset %v; want closed once at 111s and kept", levels, changes, c.offset)
	}
	for i, level := range levels[4:] {
		if level != memberClockClosed {
			t.Fatalf("probe %d: level %q after closing, want closed (levels %q)", i+5, level, levels)
		}
	}

	// After a sample, one or two misses in a row keep it; the third
	// forgets it.
	c = c.next(1, ahead, at)
	c = c.next(1, memberClockSample{}, at)
	c = c.next(1, memberClockSample{}, at)
	if !c.closed() {
		t.Fatalf("after 2 probes in a row without a sample: level %q, want closed", c.level)
	}
	c = c.next(1, memberClockSample{}, at)
	if c.level != "" {
		t.Fatalf("after 3 probes in a row without a sample: level %q, want no verdict", c.level)
	}
}

// sparseMemberClock feeds probes against leader 1 that measure offset on
// every third probe only (miss, miss, sample), one probe a minute from
// start, and returns the verdict after each probe.
func sparseMemberClock(c *memberClock, start time.Time, offset time.Duration, probes int) []*memberClock {
	out := make([]*memberClock, 0, probes)
	for i := range probes {
		sample := memberClockSample{}
		if i%3 == 2 {
			sample = memberClockSample{offset: offset, uncertainty: 400 * time.Millisecond, measured: true}
		}
		c = c.next(1, sample, start.Add(time.Duration(i)*time.Minute))
		out = append(out, c)
	}
	return out
}

// Decision 12, the hold's bound: samples one probe in three never fill 3 of
// the last 5 and never miss 3 in a row, so an unbounded hold would keep the
// last verdict for good. It is kept for at most 3 probes without a new
// median, in either direction: a member closed at 111 s whose clock is
// corrected does not stay closed on its old offset, and a member judged ok
// whose clock jumps does not stay ok. measured_at is when the median it
// reports was taken, not when the last sample came.
func TestMemberClockSparseSamplesEndAVerdict(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	for _, tc := range []struct {
		name          string
		judged, later time.Duration
		level         string
	}{
		{"closed, then the clock is corrected", 111 * time.Second, 0, memberClockClosed},
		{"ok, then the clock jumps", 0, 111 * time.Second, memberClockOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := feedMemberClock(t, nil, 1, repeatOffset(tc.judged, 5)...)
			if c.level != tc.level || !c.measuredAt.Equal(at) {
				t.Fatalf("judged on 5 samples: level %q measured_at %v, want %q at %v", c.level, c.measuredAt, tc.level, at)
			}
			start := at.Add(time.Hour)
			trail := sparseMemberClock(c, start, tc.later, 39)
			ended := -1
			for i, v := range trail {
				if v.level == "" {
					ended = i
					break
				}
				if v.offset != tc.judged {
					t.Fatalf("probe %d: offset %v while the verdict stands, want the judged %v", i+1, v.offset, tc.judged)
				}
				if v.measuredAt.After(start.Add(time.Duration(i)*time.Minute)) || v.measuredAt.Before(at) {
					t.Fatalf("probe %d: measured_at %v outside the medians taken", i+1, v.measuredAt)
				}
			}
			// The window gives a median on the first probes (old samples
			// remain) and none from the fourth on; three probes later the
			// verdict is gone.
			if ended < 0 || ended+1 > 2*memberClockForgetAfter {
				levels := make([]string, len(trail))
				for i, v := range trail {
					levels[i] = v.level
				}
				t.Fatalf("verdict over 39 sparse probes %q, want it forgotten within %d probes", levels, 2*memberClockForgetAfter)
			}
			for i, v := range trail[ended:] {
				if v.level != "" || v.offset != 0 || !v.measuredAt.IsZero() {
					t.Fatalf("probe %d after forgetting: level %q offset %v measured_at %v, want no verdict", ended+i+1, v.level, v.offset, v.measuredAt)
				}
			}
			// The medians before it ended are dated by when they were taken.
			for i, v := range trail[:ended] {
				before := c
				if i > 0 {
					before = trail[i-1]
				}
				probed := start.Add(time.Duration(i) * time.Minute)
				if !v.measuredAt.Equal(before.measuredAt) && !v.measuredAt.Equal(probed) {
					t.Fatalf("probe %d: measured_at %v is neither the last median's %v nor this probe's %v", i+1, v.measuredAt, before.measuredAt, probed)
				}
			}
		})
	}
}

func TestMemberClockLeaderTime(t *testing.T) {
	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	mono := base

	// Nil or unjudged clock returns local wall time unchanged.
	var nilClock *memberClock
	if got := nilClock.leaderTime(base.Add(112*time.Second), mono); !got.Equal(base.Add(112 * time.Second)) {
		t.Fatalf("nil clock = %v, want %v", got, base.Add(112*time.Second))
	}
	unjudged := feedMemberClock(t, nil, 1, 112*time.Second, 112*time.Second)
	if got := unjudged.leaderTime(base.Add(112*time.Second), mono); !got.Equal(base.Add(112 * time.Second)) {
		t.Fatalf("unjudged clock = %v, want local %v", got, base.Add(112*time.Second))
	}

	// Fast follower (+112 s): leaderTime subtracts offset.
	var fast *memberClock
	for i := range 3 {
		l := base.Add(time.Duration(i) * 2 * time.Second)
		m := mono.Add(time.Duration(i) * 2 * time.Second)
		w := l.Add(112 * time.Second)
		fast = fast.next(1, memberClockSample{offset: 112 * time.Second, uncertainty: 2 * time.Millisecond, measured: true, leaderClock: l, monoAt: m}, w)
	}
	// At real leader time base + 10 s (follower wall = base + 122 s, mono = mono + 10 s):
	if got := fast.leaderTime(base.Add(122*time.Second), mono.Add(10*time.Second)); !got.Equal(base.Add(10 * time.Second)) {
		t.Fatalf("fast follower leaderTime = %v, want %v", got, base.Add(10*time.Second))
	}

	// Stepping the fast follower's wall clock back to synced (base + 10 s)
	// before the median flips must NOT push leaderTime into the past: the
	// monotonic probe floor holds at base + 10 s.
	if got := fast.leaderTime(base.Add(10*time.Second), mono.Add(10*time.Second)); !got.Equal(base.Add(10 * time.Second)) {
		t.Fatalf("fast follower after backward wall step = %v, want monotonic floor %v", got, base.Add(10*time.Second))
	}

	// VM suspend: wall clock advances +10 m while monotonic clock stayed at
	// mono + 4 s. wallNow - offset advances to base + 10 m + 4 s instead of
	// stalling at the frozen monotonic anchor.
	if got := fast.leaderTime(base.Add(10*time.Minute+116*time.Second), mono.Add(4*time.Second)); !got.Equal(base.Add(10*time.Minute + 4*time.Second)) {
		t.Fatalf("VM suspend leaderTime = %v, want %v", got, base.Add(10*time.Minute+4*time.Second))
	}

	// Slow follower (-112 s): leaderTime adds +112 s so expired credentials
	// cannot outlive the leader's deadline.
	var slow *memberClock
	for i := range 3 {
		l := base.Add(time.Duration(i) * 2 * time.Second)
		m := mono.Add(time.Duration(i) * 2 * time.Second)
		w := l.Add(-112 * time.Second)
		slow = slow.next(1, memberClockSample{offset: -112 * time.Second, uncertainty: 2 * time.Millisecond, measured: true, leaderClock: l, monoAt: m}, w)
	}
	if got := slow.leaderTime(base.Add(-102*time.Second), mono.Add(10*time.Second)); !got.Equal(base.Add(10 * time.Second)) {
		t.Fatalf("slow follower leaderTime = %v, want %v", got, base.Add(10*time.Second))
	}

	// Forgotten verdict clears both offset and anchor, returning local time.
	forgotten := fast
	for range memberClockForgetAfter {
		forgotten = forgotten.next(1, memberClockSample{}, base.Add(200*time.Second))
	}
	if got := forgotten.leaderTime(base.Add(200*time.Second), mono.Add(100*time.Second)); !got.Equal(base.Add(200 * time.Second)) {
		t.Fatalf("forgotten verdict = %v, want local %v", got, base.Add(200*time.Second))
	}
}
