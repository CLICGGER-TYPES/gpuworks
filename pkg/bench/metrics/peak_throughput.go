package metrics

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// PeakThroughput contains aggregate token-rate peaks calculated over a rolling
// window. Output includes generated tokens only; Total includes input/prefill
// and generated tokens.
type PeakThroughput struct {
	Output float64
	Total  float64
}

type tokenPhase struct {
	start, end time.Time
	output     float64
	total      float64
}

type clippedPhase struct {
	start, end       int64
	outRate, totRate float64
}

type tokenInstant struct {
	at            int64
	output, total float64
}

// RollingPeakThroughput calculates the maximum aggregate token rate in any
// rolling window. Token work is prorated by overlap: input tokens occupy the
// request's prefill interval (start..TTFT), while output tokens occupy its
// decode interval (TTFT..latency). Failed requests contribute no tokens.
//
// If the observed point is shorter than window, the observed duration is used,
// which makes the peak equal to the full-point average. observedEnd should be
// captured immediately after Runner.Run returns.
//
// Complexity is O(n log n): continuous phases are accumulated into an exact
// subtraction-free piecewise-constant rate profile via a segment tree over
// compressed coordinates, integrated once into a prefix sum, and evaluated
// across all sorted candidate window starts with monotone pointers alongside
// a prefix sum over zero-duration instant events.
func RollingPeakThroughput(requests []Request, observedEnd time.Time, window time.Duration) PeakThroughput {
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
			if output == 0 && total == 0 {
				return
			}
			phase := tokenPhase{start: start, end: finish, output: output, total: total}
			if finish.After(start) {
				phases = append(phases, phase)
			} else {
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
	durNs := int64(duration)
	winNs := int64(window)
	lastStartNs := durNs - winNs

	// Clip phases and instants to [observedStart, observedEnd]. Continuous
	// rates are computed from each phase's original duration so partial overlap
	// at observedEnd keeps the exact proration fraction.
	clippedPhases := make([]clippedPhase, 0, len(phases))
	for _, phase := range phases {
		if !phase.start.Before(observedEnd) {
			continue
		}
		origDur := float64(phase.end.Sub(phase.start))
		startNs := int64(phase.start.Sub(observedStart))
		if startNs < 0 {
			startNs = 0
		}
		var endNs int64
		if phase.end.After(observedEnd) {
			endNs = durNs
		} else {
			endNs = int64(phase.end.Sub(observedStart))
		}
		if endNs <= startNs {
			continue
		}
		clippedPhases = append(clippedPhases, clippedPhase{
			start:   startNs,
			end:     endNs,
			outRate: phase.output / origDur,
			totRate: phase.total / origDur,
		})
	}
	clippedInstants := make([]tokenInstant, 0, len(instants))
	for _, event := range instants {
		if event.start.After(observedEnd) {
			continue
		}
		atNs := int64(event.start.Sub(observedStart))
		if atNs < 0 || atNs > durNs {
			continue
		}
		clippedInstants = append(clippedInstants, tokenInstant{
			at:     atNs,
			output: event.output,
			total:  event.total,
		})
	}
	if len(clippedPhases) == 0 && len(clippedInstants) == 0 {
		return PeakThroughput{}
	}

	integral := buildPhaseIntegral(clippedPhases)

	slices.SortFunc(clippedInstants, func(a, b tokenInstant) int {
		return cmp.Compare(a.at, b.at)
	})
	instPrefOut := make([]float64, len(clippedInstants)+1)
	instPrefTot := make([]float64, len(clippedInstants)+1)
	for i, ev := range clippedInstants {
		instPrefOut[i+1] = instPrefOut[i] + ev.output
		instPrefTot[i+1] = instPrefTot[i] + ev.total
	}

	candidates := make([]int64, 0, 2+4*len(clippedPhases)+2*len(clippedInstants))
	addCandidate := func(c int64) {
		if c < 0 {
			c = 0
		}
		if c > lastStartNs {
			c = lastStartNs
		}
		candidates = append(candidates, c)
	}
	candidates = append(candidates, 0, lastStartNs)
	for _, phase := range clippedPhases {
		addCandidate(phase.start)
		addCandidate(phase.end)
		addCandidate(phase.start - winNs)
		addCandidate(phase.end - winNs)
	}
	for _, ev := range clippedInstants {
		addCandidate(ev.at)
		addCandidate(ev.at - winNs)
	}
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)

	var peak PeakThroughput
	windowSeconds := window.Seconds()
	idxL, idxR := 0, 0
	instL, instR := 0, 0
	for _, start := range candidates {
		end := start + winNs
		var outputTokens, totalTokens float64
		if integral.hasPhases() {
			lOut, lTot := integral.eval(start, &idxL)
			rOut, rTot := integral.eval(end, &idxR)
			outputTokens += rOut - lOut
			totalTokens += rTot - lTot
		}
		for instL < len(clippedInstants) && clippedInstants[instL].at < start {
			instL++
		}
		for instR < len(clippedInstants) && clippedInstants[instR].at <= end {
			instR++
		}
		outputTokens += instPrefOut[instR] - instPrefOut[instL]
		totalTokens += instPrefTot[instR] - instPrefTot[instL]
		peak.Output = math.Max(peak.Output, outputTokens/windowSeconds)
		peak.Total = math.Max(peak.Total, totalTokens/windowSeconds)
	}
	return peak
}

// phaseIntegral stores the cumulative integral C(u) = integral_{-inf}^u R(x) dx
// of the aggregate continuous token rate R(x) over sorted coordinates xs.
// Rates per elementary interval [xs[k], xs[k+1]] are computed via range
// additions on a segment tree (never subtracting rates), preventing
// catastrophic floating-point cancellation when high-rate bursts overlap
// long-running low-rate phases.
type phaseIntegral struct {
	xs               []int64
	outRate, totRate []float64
	prefOut, prefTot []float64
}

func buildPhaseIntegral(phases []clippedPhase) phaseIntegral {
	if len(phases) == 0 {
		return phaseIntegral{}
	}
	xs := make([]int64, 0, 2*len(phases))
	for _, p := range phases {
		xs = append(xs, p.start, p.end)
	}
	slices.Sort(xs)
	xs = slices.Compact(xs)
	m := len(xs) - 1
	if m <= 0 {
		return phaseIntegral{}
	}
	size := 1
	for size < m {
		size <<= 1
	}
	treeOut := make([]float64, 2*size)
	treeTot := make([]float64, 2*size)
	for _, p := range phases {
		l, _ := slices.BinarySearch(xs, p.start)
		r, _ := slices.BinarySearch(xs, p.end)
		for l, r = l+size, r+size; l < r; l, r = l>>1, r>>1 {
			if l&1 == 1 {
				treeOut[l] += p.outRate
				treeTot[l] += p.totRate
				l++
			}
			if r&1 == 1 {
				r--
				treeOut[r] += p.outRate
				treeTot[r] += p.totRate
			}
		}
	}
	for i := 1; i < size; i++ {
		if treeOut[i] != 0 {
			treeOut[2*i] += treeOut[i]
			treeOut[2*i+1] += treeOut[i]
		}
		if treeTot[i] != 0 {
			treeTot[2*i] += treeTot[i]
			treeTot[2*i+1] += treeTot[i]
		}
	}
	outRate := treeOut[size : size+m]
	totRate := treeTot[size : size+m]
	prefOut := make([]float64, len(xs))
	prefTot := make([]float64, len(xs))
	for k := 0; k < m; k++ {
		dt := float64(xs[k+1] - xs[k])
		prefOut[k+1] = prefOut[k] + outRate[k]*dt
		prefTot[k+1] = prefTot[k] + totRate[k]*dt
	}
	return phaseIntegral{
		xs:      xs,
		outRate: outRate,
		totRate: totRate,
		prefOut: prefOut,
		prefTot: prefTot,
	}
}

func (p *phaseIntegral) hasPhases() bool {
	return len(p.outRate) > 0
}

// eval returns C(u) using monotone cursor *idx (u must be non-decreasing across
// calls sharing the same cursor).
func (p *phaseIntegral) eval(u int64, idx *int) (float64, float64) {
	m := len(p.outRate)
	if u <= p.xs[0] {
		return 0, 0
	}
	if u >= p.xs[m] {
		return p.prefOut[m], p.prefTot[m]
	}
	i := *idx
	for i+1 < m && p.xs[i+1] <= u {
		i++
	}
	*idx = i
	dt := float64(u - p.xs[i])
	return p.prefOut[i] + p.outRate[i]*dt, p.prefTot[i] + p.totRate[i]*dt
}
