package schedactivity

import (
	"context"
	"sort"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// SeriesQuery reads a metric's series over a range (Unix ms) at a step, those
// whose labels hold every matcher. On a control-plane cluster it asks every
// member.
type SeriesQuery = func(ctx context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) ([]dto.MonitorSeries, error)

// The gateway counts the requests it holds for a sleeping deployment and how
// long each waits (wake_hold_wait_ms, flushed as a count and as the quantiles
// of each flush interval). A window's figures are read back from them.
const (
	holdWaitMetric = "gpuworks_proxy_wake_hold_wait_ms"
	// holdWaitStep is the resolution the series are read at.
	holdWaitStep = 5 * time.Minute
)

// holdWait is a deployment's held requests over a window. The quantiles are
// nil when nothing was held or the series are not kept.
type holdWait struct {
	held     int
	p50, p95 *float64
}

// holdWaits reads each deployment's held requests and waits over [from, to].
// The count is exact (the rise of the cumulative count, a restart of the
// server counting from zero again). The quantiles are those of the flush
// intervals weighted by the requests of each: the stored series keep no
// buckets, so a window's own quantile cannot be recomputed and this is an
// approximation, which the API documents.
//
// Three reads serve every deployment (the count and two quantiles, each
// over all deployments): on a control-plane cluster each read asks every
// member, and a read per deployment would ask them once per deployment. Series
// that cannot be read leave their figures out; a nil query leaves out all.
func holdWaits(ctx context.Context, query SeriesQuery, ids []uint, from, to time.Time) map[uint]holdWait {
	out := map[uint]holdWait{}
	if query == nil || len(ids) == 0 {
		return out
	}
	wanted := make(map[string]uint, len(ids))
	for _, id := range ids {
		wanted[strconv.FormatUint(uint64(id), 10)] = id
	}
	step := holdWaitStep.Milliseconds()
	start, end := from.Add(-holdWaitStep).UnixMilli(), to.UnixMilli()
	counts, err := query(ctx, holdWaitMetric+"_count", nil, start, end, step)
	if err != nil {
		return out
	}
	weights := map[uint]map[int64]float64{} // deployment -> bucket time -> requests held in it
	held := map[uint]float64{}
	for _, series := range counts {
		id, ok := wanted[series.Labels["deployment"]]
		if !ok {
			continue
		}
		if weights[id] == nil {
			weights[id] = map[int64]float64{}
		}
		var prev float64
		for _, point := range series.Points {
			ts, value := int64(point[0]), point[1]
			rise := value - prev
			if rise < 0 {
				rise = value // the counter restarted
			}
			prev = value
			if ts < from.UnixMilli() {
				continue // the baseline before the window
			}
			weights[id][ts] += rise
			held[id] += rise
		}
	}
	results := make(map[uint]*holdWait, len(weights))
	for id := range weights {
		results[id] = &holdWait{held: int(held[id] + 0.5)}
	}
	for _, quantile := range []string{"0.5", "0.95"} {
		answer, err := query(ctx, holdWaitMetric, map[string]string{"quantile": quantile}, from.UnixMilli(), end, step)
		if err != nil {
			continue
		}
		points := map[uint][]weighted{}
		for _, s := range answer {
			id, ok := wanted[s.Labels["deployment"]]
			if !ok || results[id] == nil {
				continue
			}
			for _, point := range s.Points {
				if w := weights[id][int64(point[0])]; w > 0 {
					points[id] = append(points[id], weighted{value: point[1], weight: w})
				}
			}
		}
		for id, result := range results {
			if v, ok := weightedQuantile(points[id], quantileOf(quantile)); ok {
				if quantile == "0.5" {
					result.p50 = &v
				} else {
					result.p95 = &v
				}
			}
		}
	}
	for id, result := range results {
		out[id] = *result
	}
	return out
}

func quantileOf(label string) float64 {
	q, _ := strconv.ParseFloat(label, 64)
	return q
}

type weighted struct{ value, weight float64 }

// weightedQuantile is the smallest value at which the weights up to it reach
// q of the total.
func weightedQuantile(points []weighted, q float64) (float64, bool) {
	var total float64
	for _, p := range points {
		total += p.weight
	}
	if total <= 0 {
		return 0, false
	}
	sort.Slice(points, func(i, j int) bool { return points[i].value < points[j].value })
	var run float64
	for _, p := range points {
		run += p.weight
		if run >= q*total {
			return p.value, true
		}
	}
	return points[len(points)-1].value, true
}
