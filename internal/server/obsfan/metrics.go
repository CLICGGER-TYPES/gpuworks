package obsfan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

// metricsQuestion is a range query to another member's metrics, and where
// the previous round stopped.
type metricsQuestion struct {
	// Op is opLatest for a newest-sample query; empty is a range query.
	Op       string            `json:"op,omitempty"`
	Metric   string            `json:"metric"`
	Matchers map[string]string `json:"matchers,omitempty"`
	StartMS  int64             `json:"start_ms"`
	EndMS    int64             `json:"end_ms"`
	StepMS   int64             `json:"step_ms"`
	After    *slicePosition    `json:"after,omitempty"`
	// latest: StartMS is the oldest sample read, AsOfMS the newest, and
	// AfterKey where the previous round stopped.
	AsOfMS   *int64          `json:"as_of_ms,omitempty"`
	AfterKey json.RawMessage `json:"after_key,omitempty"`
	// ReplicaOrigin, when positive, asks the peer to answer from its shadow
	// obs-replicas/<ReplicaOrigin>/metrics.db instead of its own metrics.db.
	ReplicaOrigin uint64 `json:"replica_origin,omitempty"`
}

const opLatest = "latest"

// slicePosition is where a round of a range answer starts: the time from
// which it reads (a multiple of the step, so no bucket is split between
// rounds), how far it reads in one round, and the series it starts at
// within a slice one step wide that did not fit whole.
type slicePosition struct {
	From   int64 `json:"f"`
	Span   int64 `json:"w"`
	Series int   `json:"s,omitempty"`
}

// seriesWire is a series, or the part of one a round holds, in short keys.
type seriesWire struct {
	Labels map[string]string `json:"l"`
	Times  []int64           `json:"t"`
	Values []float64         `json:"v"`
}

// MetricsResult is a range query's series across the members.
type MetricsResult struct {
	memberdata.Coverage
	Series []tsdb.Series
}

// QueryRange answers a range query from every member's samples, merged by
// mergeRange.
func (r *Reader) QueryRange(ctx context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) (MetricsResult, error) {
	members, plan := r.membersWithReplicas(obsreplica.StoreMetrics)
	readHolder := func(ctx context.Context, h replicaHolder, q metricsQuestion) (memberdata.Chunk[[]seriesWire], bool, error) {
		if h.Peer == nil {
			var out []seriesWire
			found, err := r.Replicas.WithMetrics(h.OriginID, func(st tsdb.Store) error {
				series, qErr := st.QueryRange(metric, matchers, startMS, endMS, stepMS)
				if qErr != nil {
					return qErr
				}
				out = seriesToWire(series)
				return nil
			})
			return memberdata.Chunk[[]seriesWire]{Value: out}, found, err
		}
		q.ReplicaOrigin = h.OriginID
		var chunk memberdata.Chunk[[]seriesWire]
		err := r.ask(ctx, *h.Peer, MetricsModule, q, &chunk)
		return chunk, err == nil, err
	}
	collect := memberdata.Collect[[]seriesWire]{
		Members: members,
		Ask: func(ctx context.Context, m memberdata.Member, after json.RawMessage) (memberdata.Chunk[[]seriesWire], error) {
			if m.Self {
				series, err := r.Metrics.QueryRange(metric, matchers, startMS, endMS, stepMS)
				return memberdata.Chunk[[]seriesWire]{Value: seriesToWire(series)}, err
			}
			q := metricsQuestion{Metric: metric, Matchers: matchers, StartMS: startMS, EndMS: endMS, StepMS: stepMS}
			if len(after) > 0 {
				q.After = &slicePosition{}
				if err := json.Unmarshal(after, q.After); err != nil {
					return memberdata.Chunk[[]seriesWire]{}, err
				}
			}
			if h, ok := plan.directHolder(m.ID); ok {
				chunk, _, err := readHolder(ctx, h, q)
				return chunk, err
			}
			if h, ok := plan.activeFallback(m.ID); ok {
				chunk, _, err := readHolder(ctx, h, q)
				return chunk, err
			}
			var chunk memberdata.Chunk[[]seriesWire]
			err := r.ask(ctx, m, MetricsModule, q, &chunk)
			if err != nil && len(after) == 0 {
				if h, ok := plan.resolveFallback(ctx, m.ID); ok {
					if fallback, found, fbErr := readHolder(ctx, h, q); found || fbErr != nil {
						return fallback, fbErr
					}
				}
			}
			return chunk, err
		},
		Merge: func(into *[]seriesWire, round []seriesWire) { *into = append(*into, round...) },
	}
	gathered, err := collect.Gather(ctx)
	if err != nil {
		return MetricsResult{}, err
	}
	return MetricsResult{Coverage: gathered.Coverage, Series: mergeRange(gathered.Parts)}, nil
}

// labelKey names a label set the same on every member.
func labelKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(0)
		b.WriteString(labels[k])
		b.WriteByte(0)
	}
	return b.String()
}

func seriesToWire(series []tsdb.Series) []seriesWire {
	out := make([]seriesWire, 0, len(series))
	for _, s := range series {
		w := seriesWire{Labels: s.Labels, Times: make([]int64, 0, len(s.Points)), Values: make([]float64, 0, len(s.Points))}
		for _, p := range s.Points {
			w.Times = append(w.Times, p.TimeMS)
			w.Values = append(w.Values, p.Value)
		}
		out = append(out, w)
	}
	return out
}

// nextRoomReserve leaves room in a round for where the next one starts.
const nextRoomReserve = len(`{"value":[],"next":{"f":-9223372036854775808,"w":9223372036854775807,"s":2147483647}}`)

// firstSpanSteps is how many steps the first round of a range answer reads.
const firstSpanSteps = 64

// answerMetrics is a round of this member's answer to a range query for
// another member: the samples of one slice of the range, the slice as wide
// as fits in limit bytes. The member keeps no state between rounds. A round
// reads only its own slice: one that does not fit is halved and read again
// (the halves together cost at most the first read), one that fits makes
// the next twice as wide, so the whole answer reads about each sample once.
// A slice one step wide that still does not fit is cut by series.
func (r *Reader) answerMetrics(q metricsQuestion, limit int) ([]byte, error) {
	if q.ReplicaOrigin > 0 {
		if r.Replicas == nil {
			return nil, errors.New("metrics replica pool is not available")
		}
		var out []byte
		found, err := r.Replicas.WithMetrics(q.ReplicaOrigin, func(st tsdb.Store) error {
			var qErr error
			out, qErr = answerMetricsFrom(st, q, limit)
			return qErr
		})
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("no metrics replica for origin %d", q.ReplicaOrigin)
		}
		return out, nil
	}
	return answerMetricsFrom(r.Metrics, q, limit)
}

func answerMetricsFrom(st tsdb.Store, q metricsQuestion, limit int) ([]byte, error) {
	if q.StepMS <= 0 || q.EndMS < q.StartMS {
		return nil, errors.New("the range query has no step or no range")
	}
	at := slicePosition{From: q.StartMS, Span: firstSpanSteps * q.StepMS}
	if q.After != nil {
		at = *q.After
	}
	if at.Span < q.StepMS || at.From < q.StartMS || at.Series < 0 {
		return nil, errors.New("the range answer's round is not one it gave")
	}
	room := limit - nextRoomReserve
	for {
		// The slice ends before a multiple of the step, so its last bucket
		// is whole; the range's end closes the last slice.
		to := (at.From+at.Span)/q.StepMS*q.StepMS - 1
		if to < at.From {
			to = at.From + q.StepMS - 1
		}
		last := to >= q.EndMS
		if last {
			to = q.EndMS
		}
		series, err := st.QueryRange(q.Metric, q.Matchers, at.From, to, q.StepMS)
		if err != nil {
			return nil, err
		}
		wire := nonEmpty(seriesToWire(series))
		if at.Series > len(wire) {
			return nil, errors.New("the range answer's round is past its series")
		}
		wire = wire[at.Series:]
		n, raw, err := memberdata.FitPrefix(wire, room, func(items []seriesWire) ([]byte, error) {
			return json.Marshal(memberdata.Chunk[[]seriesWire]{Value: items})
		})
		if err != nil {
			return nil, err
		}
		if n == len(wire) {
			if last {
				return raw, nil
			}
			next, _ := json.Marshal(slicePosition{From: to + 1, Span: at.Span * 2})
			return json.Marshal(memberdata.Chunk[[]seriesWire]{Value: wire, Next: next})
		}
		if span := at.Span / 2 / q.StepMS * q.StepMS; span >= q.StepMS && at.Series == 0 && to-at.From+1 > q.StepMS {
			at.Span = span
			continue
		}
		// One step that does not fit whole: the series that do, the rest
		// in the next round of the same step.
		if n == 0 {
			return nil, fmt.Errorf("one series of one step is larger than %d bytes", limit)
		}
		next, _ := json.Marshal(slicePosition{From: at.From, Span: q.StepMS, Series: at.Series + n})
		return json.Marshal(memberdata.Chunk[[]seriesWire]{Value: wire[:n], Next: next})
	}
}

// nonEmpty drops the series with no sample in a slice: they come again
// with the slices that have their samples.
func nonEmpty(series []seriesWire) []seriesWire {
	out := series[:0]
	for _, s := range series {
		if len(s.Times) > 0 {
			out = append(out, s)
		}
	}
	return out
}
