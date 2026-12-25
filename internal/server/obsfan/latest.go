package obsfan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

// latestWire is a newest sample in an answer, in short keys.
type latestWire struct {
	Labels map[string]string `json:"l"`
	Value  float64           `json:"v"`
	TimeMS int64             `json:"t"`
}

// LatestResult is the newest sample of each series across the members.
type LatestResult struct {
	memberdata.Coverage
	Points []tsdb.LatestPoint
}

// LatestMetrics answers a newest-sample query from every member's samples
// (tsdb.Store.QueryLatest), merged by mergeLatest. asOfMS, when given,
// bounds the samples as QueryLatest's does.
func (r *Reader) LatestMetrics(ctx context.Context, metric string, matchers map[string]string, sinceMS int64, asOfMS ...int64) (LatestResult, error) {
	var asOf *int64
	if len(asOfMS) > 0 {
		asOf = &asOfMS[0]
	}
	members, plan := r.membersWithReplicas(obsreplica.StoreMetrics)
	readHolder := func(ctx context.Context, h replicaHolder, q metricsQuestion) (memberdata.Chunk[[]latestWire], bool, error) {
		if h.Peer == nil {
			var pts []latestWire
			found, err := r.Replicas.WithMetrics(h.OriginID, func(st tsdb.Store) error {
				var qErr error
				pts, qErr = latestFrom(st, metric, matchers, sinceMS, asOf)
				return qErr
			})
			return memberdata.Chunk[[]latestWire]{Value: pts}, found, err
		}
		q.ReplicaOrigin = h.OriginID
		var chunk memberdata.Chunk[[]latestWire]
		err := r.ask(ctx, *h.Peer, MetricsModule, q, &chunk)
		return chunk, err == nil, err
	}
	collect := memberdata.Collect[[]latestWire]{
		Members: members,
		Ask: func(ctx context.Context, m memberdata.Member, after json.RawMessage) (memberdata.Chunk[[]latestWire], error) {
			if m.Self {
				points, err := r.latestOwn(metric, matchers, sinceMS, asOf)
				return memberdata.Chunk[[]latestWire]{Value: points}, err
			}
			q := metricsQuestion{Op: opLatest, Metric: metric, Matchers: matchers, StartMS: sinceMS, AsOfMS: asOf, AfterKey: after}
			if h, ok := plan.directHolder(m.ID); ok {
				chunk, _, err := readHolder(ctx, h, q)
				return chunk, err
			}
			if h, ok := plan.activeFallback(m.ID); ok {
				chunk, _, err := readHolder(ctx, h, q)
				return chunk, err
			}
			var chunk memberdata.Chunk[[]latestWire]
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
		Merge: func(into *[]latestWire, round []latestWire) { *into = append(*into, round...) },
	}
	gathered, err := collect.Gather(ctx)
	if err != nil {
		return LatestResult{}, err
	}
	return LatestResult{Coverage: gathered.Coverage, Points: mergeLatest(gathered.Parts)}, nil
}

func (r *Reader) latestOwn(metric string, matchers map[string]string, sinceMS int64, asOf *int64) ([]latestWire, error) {
	return latestFrom(r.Metrics, metric, matchers, sinceMS, asOf)
}

func latestFrom(st tsdb.Store, metric string, matchers map[string]string, sinceMS int64, asOf *int64) ([]latestWire, error) {
	var points []tsdb.LatestPoint
	var err error
	if asOf != nil {
		points, err = st.QueryLatest(metric, matchers, sinceMS, *asOf)
	} else {
		points, err = st.QueryLatest(metric, matchers, sinceMS)
	}
	if err != nil {
		return nil, err
	}
	out := make([]latestWire, 0, len(points))
	for _, p := range points {
		out = append(out, latestWire{Labels: p.Labels, Value: p.Value, TimeMS: p.TimeMS})
	}
	return out, nil
}

// answerLatest is a round of this member's newest samples for another
// member, in label order from after the previous round's last.
func (r *Reader) answerLatest(q metricsQuestion, limit int) ([]byte, error) {
	if q.ReplicaOrigin > 0 {
		if r.Replicas == nil {
			return nil, errors.New("metrics replica pool is not available")
		}
		var points []latestWire
		found, err := r.Replicas.WithMetrics(q.ReplicaOrigin, func(st tsdb.Store) error {
			var qErr error
			points, qErr = latestFrom(st, q.Metric, q.Matchers, q.StartMS, q.AsOfMS)
			return qErr
		})
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("no metrics replica for origin %d", q.ReplicaOrigin)
		}
		return answerSorted(points, func(p latestWire) string { return labelKey(p.Labels) }, q.AfterKey, limit)
	}
	points, err := r.latestOwn(q.Metric, q.Matchers, q.StartMS, q.AsOfMS)
	if err != nil {
		return nil, err
	}
	return answerSorted(points, func(p latestWire) string { return labelKey(p.Labels) }, q.AfterKey, limit)
}

// sortedNext is where the next round of a sorted answer starts: after the
// item of this key.
type sortedNext struct {
	Key string `json:"k"`
}

// answerSorted is a round of items for another member: sorted by key (a
// key names one item), the
// ones after the previous round's last key that fit in limit bytes, and
// where the next round starts when some are left. The member keeps no state
// between rounds: each reads its items again and skips to after.
func answerSorted[T any](items []T, key func(T) string, after json.RawMessage, limit int) ([]byte, error) {
	sort.SliceStable(items, func(i, j int) bool { return key(items[i]) < key(items[j]) })
	if len(after) > 0 {
		var from sortedNext
		if err := json.Unmarshal(after, &from); err != nil {
			return nil, errors.New("the round is not one an answer gave")
		}
		start := sort.Search(len(items), func(i int) bool { return key(items[i]) > from.Key })
		items = items[start:]
	}
	room := limit - len(`,"next":{"k":""}`) - maxKeyRoom
	n, raw, err := memberdata.FitPrefix(items, room, func(part []T) ([]byte, error) {
		return json.Marshal(memberdata.Chunk[[]T]{Value: part})
	})
	if err != nil {
		return nil, err
	}
	if n == len(items) {
		return raw, nil
	}
	if n == 0 {
		return nil, fmt.Errorf("one item is larger than %d bytes", limit)
	}
	next, err := json.Marshal(sortedNext{Key: key(items[n-1])})
	if err != nil {
		return nil, err
	}
	raw, err = json.Marshal(memberdata.Chunk[[]T]{Value: items[:n], Next: next})
	if err == nil && len(raw) > limit {
		return nil, fmt.Errorf("an answer with its next key is larger than %d bytes", limit)
	}
	return raw, err
}

// maxKeyRoom is the room an answer leaves for the next round's key.
const maxKeyRoom = 4 << 10
