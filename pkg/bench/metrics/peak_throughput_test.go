package metrics

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"
)

// rollingPeakThroughputReference is the direct O(n^2) mathematical definition
// of RollingPeakThroughput: evaluate the exact overlap sum of every phase and
// instant at every clamped candidate window start. Used only in tests to verify
// equivalence of the O(n log n) implementation.
func rollingPeakThroughputReference(requests []Request, observedEnd time.Time, window time.Duration) PeakThroughput {
	if window <= 0 {
		window = 10 * time.Second
	}
	var phases []tokenPhase
	var instants []tokenPhase
	var observedStart time.Time
	for _, r := range requests {
		if r.Error != nil || r.StartedAt.IsZero() {
			continue
		}
		end := r.StartedAt.Add(r.Latency)
		if end.Before(r.StartedAt) {
			end = r.StartedAt
		}
		if observedStart.IsZero() || r.StartedAt.Before(observedStart) {
			observedStart = r.StartedAt
		}
		prefillEnd := r.StartedAt.Add(r.TTFT)
		if prefillEnd.Before(r.StartedAt) {
			prefillEnd = r.StartedAt
		}
		if prefillEnd.After(end) {
			prefillEnd = end
		}
		appendPhase := func(start, finish time.Time, output, total float64) {
			phase := tokenPhase{start: start, end: finish, output: output, total: total}
			if finish.After(start) {
				phases = append(phases, phase)
			} else if output != 0 || total != 0 {
				instants = append(instants, phase)
			}
		}
		appendPhase(r.StartedAt, prefillEnd, 0, float64(r.InputTokens))
		appendPhase(prefillEnd, end, float64(r.OutputTokens), float64(r.OutputTokens))
	}
	if observedStart.IsZero() || !observedEnd.After(observedStart) {
		return PeakThroughput{}
	}
	duration := observedEnd.Sub(observedStart)
	if duration < window {
		window = duration
	}
	if window <= 0 {
		return PeakThroughput{}
	}
	lastStart := observedEnd.Add(-window)
	candidates := []time.Time{observedStart, lastStart}
	addCandidate := func(candidate time.Time) {
		if candidate.Before(observedStart) {
			candidate = observedStart
		}
		if candidate.After(lastStart) {
			candidate = lastStart
		}
		candidates = append(candidates, candidate)
	}
	for _, phase := range append(append([]tokenPhase(nil), phases...), instants...) {
		addCandidate(phase.start)
		addCandidate(phase.end)
		addCandidate(phase.start.Add(-window))
		addCandidate(phase.end.Add(-window))
	}
	var peak PeakThroughput
	windowSeconds := window.Seconds()
	for _, start := range candidates {
		end := start.Add(window)
		var outputTokens, totalTokens float64
		for _, phase := range phases {
			overlapStart := phase.start
			if start.After(overlapStart) {
				overlapStart = start
			}
			overlapEnd := phase.end
			if end.Before(overlapEnd) {
				overlapEnd = end
			}
			if !overlapEnd.After(overlapStart) {
				continue
			}
			fraction := float64(overlapEnd.Sub(overlapStart)) / float64(phase.end.Sub(phase.start))
			outputTokens += phase.output * fraction
			totalTokens += phase.total * fraction
		}
		for _, event := range instants {
			if !event.start.Before(start) && !event.start.After(end) {
				outputTokens += event.output
				totalTokens += event.total
			}
		}
		peak.Output = math.Max(peak.Output, outputTokens/windowSeconds)
		peak.Total = math.Max(peak.Total, totalTokens/windowSeconds)
	}
	return peak
}

func assertPeakClose(t *testing.T, got, want PeakThroughput) {
	t.Helper()
	closeRel := func(name string, a, b float64) {
		tol := 1e-9 * math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
		if math.Abs(a-b) > tol {
			t.Fatalf("%s = %.12g, want %.12g (diff=%.3e > tol=%.3e)", name, a, b, math.Abs(a-b), tol)
		}
	}
	closeRel("peak.Output", got.Output, want.Output)
	closeRel("peak.Total", got.Total, want.Total)
}

func TestRollingPeakEdgeCases(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	cases := []struct {
		name        string
		requests    []Request
		observedEnd time.Time
		window      time.Duration
	}{
		{
			name:        "nil requests",
			requests:    nil,
			observedEnd: base.Add(10 * time.Second),
			window:      5 * time.Second,
		},
		{
			name:        "empty requests",
			requests:    []Request{},
			observedEnd: base.Add(10 * time.Second),
			window:      5 * time.Second,
		},
		{
			name: "only errors and zero StartedAt",
			requests: []Request{
				{StartedAt: base, Latency: time.Second, InputTokens: 50, OutputTokens: 50, Error: errors.New("err")},
				{Latency: time.Second, InputTokens: 50, OutputTokens: 50},
			},
			observedEnd: base.Add(10 * time.Second),
			window:      5 * time.Second,
		},
		{
			name: "observedEnd equal or before observedStart",
			requests: []Request{
				{StartedAt: base, Latency: time.Second, InputTokens: 10, OutputTokens: 20},
			},
			observedEnd: base,
			window:      5 * time.Second,
		},
		{
			name: "default window when non-positive",
			requests: []Request{
				{StartedAt: base, TTFT: 2 * time.Second, Latency: 20 * time.Second, InputTokens: 100, OutputTokens: 180},
			},
			observedEnd: base.Add(20 * time.Second),
			window:      0,
		},
		{
			name: "zero duration instant request",
			requests: []Request{
				{StartedAt: base, TTFT: 0, Latency: 0, InputTokens: 30, OutputTokens: 70},
			},
			observedEnd: base.Add(10 * time.Second),
			window:      2 * time.Second,
		},
		{
			name: "multiple instants on exact window boundaries and past observedEnd",
			requests: []Request{
				{StartedAt: base, Latency: 0, InputTokens: 10, OutputTokens: 20},
				{StartedAt: base.Add(5 * time.Second), Latency: 0, InputTokens: 30, OutputTokens: 40},
				{StartedAt: base.Add(5 * time.Second), Latency: 0, InputTokens: 5, OutputTokens: 15},
				{StartedAt: base.Add(10 * time.Second), Latency: 0, InputTokens: 25, OutputTokens: 35},
				{StartedAt: base.Add(12 * time.Second), Latency: 0, InputTokens: 999, OutputTokens: 999},
			},
			observedEnd: base.Add(10 * time.Second),
			window:      5 * time.Second,
		},
		{
			name: "negative latency and TTFT exceeding latency",
			requests: []Request{
				{StartedAt: base, TTFT: -time.Second, Latency: -2 * time.Second, InputTokens: 10, OutputTokens: 20},
				{StartedAt: base.Add(time.Second), TTFT: 5 * time.Second, Latency: 2 * time.Second, InputTokens: 60, OutputTokens: 40},
				{StartedAt: base.Add(3 * time.Second), TTFT: -500 * time.Millisecond, Latency: 2 * time.Second, InputTokens: 50, OutputTokens: 80},
			},
			observedEnd: base.Add(10 * time.Second),
			window:      3 * time.Second,
		},
		{
			name: "phases extending past and starting after observedEnd",
			requests: []Request{
				{StartedAt: base, TTFT: 2 * time.Second, Latency: 15 * time.Second, InputTokens: 100, OutputTokens: 130},
				{StartedAt: base.Add(8 * time.Second), TTFT: 4 * time.Second, Latency: 10 * time.Second, InputTokens: 80, OutputTokens: 120},
				{StartedAt: base.Add(12 * time.Second), TTFT: time.Second, Latency: 5 * time.Second, InputTokens: 500, OutputTokens: 500},
			},
			observedEnd: base.Add(10 * time.Second),
			window:      4 * time.Second,
		},
		{
			name: "zero token requests still anchor observedStart",
			requests: []Request{
				{StartedAt: base, TTFT: time.Second, Latency: 2 * time.Second, InputTokens: 0, OutputTokens: 0},
				{StartedAt: base.Add(4 * time.Second), TTFT: time.Second, Latency: 2 * time.Second, InputTokens: 40, OutputTokens: 60},
			},
			observedEnd: base.Add(6 * time.Second),
			window:      10 * time.Second,
		},
		{
			name: "zero tokens only",
			requests: []Request{
				{StartedAt: base, TTFT: time.Second, Latency: 2 * time.Second},
			},
			observedEnd: base.Add(5 * time.Second),
			window:      2 * time.Second,
		},
		{
			name: "high contrast overlapping rates without cancellation drift",
			requests: []Request{
				// Long low-rate phase spanning 100s (1 output token/s)
				{StartedAt: base, TTFT: 0, Latency: 100 * time.Second, OutputTokens: 100},
				// 1ns spike with huge input rate (total=1e9, output=0) overlapping at t=1s
				{StartedAt: base.Add(time.Second), TTFT: time.Nanosecond, Latency: time.Nanosecond, InputTokens: 1_000_000_000, OutputTokens: 0},
				// Small decode burst at t=80s; peak.Output must still see the slow phase + burst accurately
				{StartedAt: base.Add(80 * time.Second), TTFT: 0, Latency: 5 * time.Second, OutputTokens: 25},
			},
			observedEnd: base.Add(100 * time.Second),
			window:      5 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RollingPeakThroughput(tc.requests, tc.observedEnd, tc.window)
			want := rollingPeakThroughputReference(tc.requests, tc.observedEnd, tc.window)
			assertPeakClose(t, got, want)
		})
	}
}

func TestRollingPeakThroughputMatchesReferenceRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(1214))
	base := time.Unix(1_700_000_000, 0).UTC()
	for trial := 0; trial < 300; trial++ {
		n := rng.Intn(70) + 1
		spanMs := int64(rng.Intn(30_000) + 100)
		reqs := make([]Request, n)
		for i := range reqs {
			r := Request{}
			// Occasionally zero StartedAt or error
			if rng.Intn(15) != 0 {
				r.StartedAt = base.Add(time.Duration(rng.Int63n(spanMs)) * time.Millisecond)
			}
			if rng.Intn(12) == 0 {
				r.Error = errors.New("fail")
			}
			switch rng.Intn(6) {
			case 0: // zero latency (instant)
				r.Latency = 0
				r.TTFT = 0
			case 1: // negative latency / TTFT
				r.Latency = -time.Duration(rng.Intn(500)) * time.Millisecond
				r.TTFT = -time.Duration(rng.Intn(500)) * time.Millisecond
			case 2: // TTFT > Latency (all prefill, instant decode)
				r.Latency = time.Duration(rng.Intn(2000)+1) * time.Millisecond
				r.TTFT = r.Latency + time.Duration(rng.Intn(1000))*time.Millisecond
			case 3: // TTFT == 0 (instant prefill, all decode)
				r.Latency = time.Duration(rng.Intn(2000)+1) * time.Millisecond
				r.TTFT = 0
			default: // normal prefill + decode
				r.Latency = time.Duration(rng.Intn(4000)+1) * time.Millisecond
				r.TTFT = time.Duration(rng.Int63n(int64(r.Latency) + 1))
			}
			if rng.Intn(10) != 0 {
				r.InputTokens = rng.Intn(2000)
			}
			if rng.Intn(10) != 0 {
				r.OutputTokens = rng.Intn(1000)
			}
			reqs[i] = r
		}
		// Pick observedEnd sometimes before max end, sometimes after
		endOffsetMs := int64(rng.Intn(int(spanMs)+4000)) - 1000
		observedEnd := base.Add(time.Duration(endOffsetMs) * time.Millisecond)
		var window time.Duration
		switch rng.Intn(4) {
		case 0:
			window = 0 // default 10s
		case 1:
			window = time.Duration(rng.Intn(500)+1) * time.Millisecond
		case 2:
			window = time.Duration(rng.Intn(10_000)+500) * time.Millisecond
		case 3:
			window = 60 * time.Second // longer than span
		}
		got := RollingPeakThroughput(reqs, observedEnd, window)
		want := rollingPeakThroughputReference(reqs, observedEnd, window)
		assertPeakClose(t, got, want)
	}
}

func FuzzRollingPeakThroughput(f *testing.F) {
	f.Add(int64(1), uint8(10), int64(5000), int64(1000))
	f.Add(int64(42), uint8(25), int64(10000), int64(0))
	f.Add(int64(99), uint8(40), int64(3000), int64(1500))
	f.Fuzz(func(t *testing.T, seed int64, count uint8, spanMs, winMs int64) {
		n := int(count%50) + 1
		if spanMs <= 0 {
			spanMs = 1
		}
		if spanMs > 60_000 {
			spanMs = 60_000
		}
		if winMs < 0 {
			winMs = 0
		}
		if winMs > 120_000 {
			winMs = 120_000
		}
		rng := rand.New(rand.NewSource(seed))
		base := time.Unix(1_700_000_000, 0).UTC()
		reqs := make([]Request, n)
		for i := range reqs {
			reqs[i] = Request{
				StartedAt:    base.Add(time.Duration(rng.Int63n(spanMs)) * time.Millisecond),
				TTFT:         time.Duration(rng.Intn(3000)-200) * time.Millisecond,
				Latency:      time.Duration(rng.Intn(4000)-200) * time.Millisecond,
				InputTokens:  rng.Intn(1000),
				OutputTokens: rng.Intn(1000),
			}
			if rng.Intn(8) == 0 {
				reqs[i].Error = errors.New("err")
			}
		}
		observedEnd := base.Add(time.Duration(rng.Int63n(spanMs+2000)) * time.Millisecond)
		window := time.Duration(winMs) * time.Millisecond
		got := RollingPeakThroughput(reqs, observedEnd, window)
		want := rollingPeakThroughputReference(reqs, observedEnd, window)
		assertPeakClose(t, got, want)
	})
}

func TestRollingPeakThroughputScale10000(t *testing.T) {
	const n = 10_000
	base := time.Unix(1_700_000_000, 0).UTC()
	span := 8 * time.Minute
	reqs := make([]Request, n)
	for i := range reqs {
		reqs[i] = Request{
			StartedAt:    base.Add(time.Duration(int64(span) * int64(i) / n)),
			TTFT:         40 * time.Millisecond,
			Latency:      200 * time.Millisecond,
			InputTokens:  512,
			OutputTokens: 128,
		}
	}
	end := base.Add(span + 200*time.Millisecond)
	start := time.Now()
	peak := RollingPeakThroughput(reqs, end, 10*time.Second)
	elapsed := time.Since(start)
	// Uniform 10,000 requests across 480s -> ~208.33 req / 10s * 128 out = ~2666.7 tok/s.
	if peak.Output < 2600 || peak.Output > 2750 || peak.Total < 13000 || peak.Total > 13600 {
		t.Fatalf("unexpected peak for uniform 10k requests: %+v", peak)
	}
	// Budget allows generous headroom under -race while catching any O(n^2) regression (which takes >25s).
	if elapsed > 500*time.Millisecond {
		t.Fatalf("RollingPeakThroughput(%d requests) took %v, want < 500ms", n, elapsed)
	}
}

func BenchmarkRollingPeakThroughput(b *testing.B) {
	base := time.Unix(1_700_000_000, 0).UTC()
	span := 8 * time.Minute
	for _, n := range []int{1000, 3000, 6792, 10_000} {
		reqs := make([]Request, n)
		for i := range reqs {
			reqs[i] = Request{
				StartedAt:    base.Add(time.Duration(int64(span) * int64(i) / int64(n))),
				TTFT:         40 * time.Millisecond,
				Latency:      200 * time.Millisecond,
				InputTokens:  512,
				OutputTokens: 128,
			}
		}
		end := base.Add(span + 200*time.Millisecond)
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = RollingPeakThroughput(reqs, end, 10*time.Second)
			}
		})
	}
}
