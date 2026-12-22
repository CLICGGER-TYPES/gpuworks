package benchexec

import (
	"encoding/json"
	"math"
	"sort"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/search"
)

// ComputeVerdict derives the durable, objective interpretation of a terminal
// benchmark run from its recorded points and terminal status.
func ComputeVerdict(run *store.BenchmarkRun, points []store.BenchmarkPoint, st proto.BenchmarkStatus) (store.BenchmarkVerdict, bool) {
	if st.State == "failed" {
		return store.BenchmarkVerdict{Kind: "failed", BestPointSeq: bestOutputPoint(points).Seq}, true
	}
	if st.State != "done" || st.StopReason == "" {
		return store.BenchmarkVerdict{}, false
	}
	if run.Mode == "" || run.Mode == string(search.Grid) {
		if st.StopReason != proto.BenchmarkStopGridExhausted {
			return store.BenchmarkVerdict{}, false
		}
		doc, err := search.ParseDocument([]byte(run.Search))
		if err != nil {
			return store.BenchmarkVerdict{}, false
		}
		observations := make([]search.Observation, 0, len(points))
		seqByObservation := make(map[search.Observation]int, len(points))
		for _, point := range points {
			if point.State == "canceled" || point.State == "failed" {
				continue
			}
			observation := benchmarkObservation(point)
			observations = append(observations, observation)
			if _, exists := seqByObservation[observation]; !exists {
				seqByObservation[observation] = point.Seq
			}
		}
		verdict := store.BenchmarkVerdict{Kind: "grid_done"}
		if best, ok := search.BestMeasured(observations, doc.SLA()); ok {
			verdict.BestPointSeq = seqByObservation[best]
		}
		return verdict, true
	}

	strategy, err := search.NewJSON(run.Mode, []byte(run.Search))
	if err != nil {
		return store.BenchmarkVerdict{}, false
	}
	seqByObservation := make(map[search.Observation]int, len(points))
	for _, point := range points {
		observation := benchmarkObservation(point)
		if _, exists := seqByObservation[observation]; !exists {
			seqByObservation[observation] = point.Seq
		}
		strategy.Observe(observation)
	}

	if run.Mode == string(search.Saturation) {
		lastGain := throughputGainPct(points)
		if st.StopReason == proto.BenchmarkStopHitMaxConcurrency && lastGain >= minThroughputGainPct(run.Search) {
			last := highestConcurrencyPoint(points)
			return store.BenchmarkVerdict{Kind: "truncated", BestPointSeq: last.Seq, SaturationConcurrency: last.Concurrency, HeadroomPct: lastGain}, true
		}
		best, ok := strategy.SaturationPoint()
		if !ok {
			p := bestOutputPoint(points)
			return store.BenchmarkVerdict{Kind: "saturated", BestPointSeq: p.Seq, SaturationConcurrency: p.Concurrency, HeadroomPct: lastGain}, true
		}
		return store.BenchmarkVerdict{Kind: "saturated", BestPointSeq: seqByObservation[best], SaturationConcurrency: best.Point.Concurrency, HeadroomPct: lastGain}, true
	}

	if run.Mode == string(search.SLA) {
		if best, ok := strategy.Best(); ok {
			return store.BenchmarkVerdict{Kind: "sla_met", BestPointSeq: seqByObservation[best], SLAMaxConcurrency: best.Point.Concurrency}, true
		}
		closest := closestSLAPoint(run.Search, points)
		return store.BenchmarkVerdict{Kind: "sla_none", BestPointSeq: closest.Seq, Violated: benchmarkSLAViolations(run.Search, closest)}, true
	}
	return store.BenchmarkVerdict{}, false
}

func benchmarkObservation(p store.BenchmarkPoint) search.Observation {
	total := p.Success + p.Errors
	successRate := float64(0)
	if total > 0 {
		successRate = float64(p.Success) / float64(total)
	}
	return search.WithEvidence(search.Observation{
		Point:      benchmarkSearchPoint(p),
		Throughput: p.OutputTput, TotalThroughput: p.TotalTput, RequestTput: p.RequestTput,
		SuccessRate: successRate, AvgTTFT: p.AvgTTFT, P99TTFT: p.P99TTFT,
		AvgTPOT: p.AvgTPOT, P50TPOT: p.P50TPOT, P99TPOT: p.P99TPOT, AvgLatency: p.AvgLatency, P99Latency: p.P99Latency,
	}, json.RawMessage(p.LongTail))
}

func benchmarkSearchPoint(p store.BenchmarkPoint) search.Point {
	return search.Point{Concurrency: p.Concurrency, ISL: p.TargetISL, OSL: p.TargetOSL, RequestRate: p.RequestRate}
}

func bestOutputPoint(points []store.BenchmarkPoint) store.BenchmarkPoint {
	var best store.BenchmarkPoint
	for _, p := range points {
		if p.State != "" && p.State != "done" {
			continue
		}
		if best.Seq == 0 || p.OutputTput > best.OutputTput {
			best = p
		}
	}
	return best
}

func highestConcurrencyPoint(points []store.BenchmarkPoint) store.BenchmarkPoint {
	var best store.BenchmarkPoint
	for _, p := range points {
		if best.Seq == 0 || p.Concurrency > best.Concurrency {
			best = p
		}
	}
	return best
}

func throughputGainPct(points []store.BenchmarkPoint) float64 {
	ordered := append([]store.BenchmarkPoint(nil), points...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Concurrency < ordered[j].Concurrency })
	if len(ordered) < 2 || ordered[len(ordered)-2].OutputTput <= 0 {
		return 0
	}
	return round2((ordered[len(ordered)-1].OutputTput/ordered[len(ordered)-2].OutputTput - 1) * 100)
}

func minThroughputGainPct(raw string) float64 {
	var cfg struct {
		Value float64 `json:"min_throughput_gain"`
	}
	_ = json.Unmarshal([]byte(raw), &cfg)
	if cfg.Value <= 0 {
		cfg.Value = .05
	}
	return cfg.Value * 100
}

func benchmarkSLAViolations(raw string, p store.BenchmarkPoint) []store.BenchmarkVerdictViolation {
	doc, _ := search.ParseDocument([]byte(raw))
	var out []store.BenchmarkVerdictViolation
	for _, v := range doc.SLA().Violations(benchmarkObservation(p)) {
		out = append(out, store.BenchmarkVerdictViolation{Metric: v.Metric, Limit: v.Limit, Actual: round2(v.Actual), Reason: v.Reason})
	}
	return out
}

func closestSLAPoint(raw string, points []store.BenchmarkPoint) store.BenchmarkPoint {
	var best store.BenchmarkPoint
	bestDistance := math.Inf(1)
	for _, p := range points {
		distance := float64(len(benchmarkSLAViolations(raw, p)))
		if distance < bestDistance || (distance == bestDistance && p.Concurrency > best.Concurrency) {
			best, bestDistance = p, distance
		}
	}
	return best
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
