package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	metricStatsRowsDroppedTotal = "gpuworks_stats_rows_dropped_total"
	statsDropReasonUnwritten    = "unwritten"
	statsDropReasonForgotten    = "forgotten"
)

// statsDropTracker records cumulative replicated statistics rows dropped by
// this process without writing, by reason, together with the last cumulative
// count emitted to local metrics.db so samples are written only when a counter
// advances (GWKS-1140). Guarded by opsStats.mu.
type statsDropTracker struct {
	unwritten        int64
	emittedUnwritten int64
	forgotten        int64
	emittedForgotten int64
}

// The token usage and replicated statistics write-out of this process as a
// metering writer (ADR 0103 decision 2; ADR 0120 decision 4.4): token usage
// writes every minute, empty or not, on its own worker (usage_flush,
// refinement 8.4); quality and GPU utilization deltas write every five
// minutes (or on term end / stop) through the same metering_writers row and
// monotonic stamp so unknown-outcome writes never double-count.

// unresolvedWarnAfter is how old the oldest write of unknown outcome gets
// before the log says so: writes are kept, never capped (ADR 0103
// refinement 8.8), so this is how an operator notices.
const unresolvedWarnAfter = 10 * time.Minute

// tokenWriteFirstTime bounds the write that registers the writer when
// business starts: a database that does not answer in time leaves it to
// the first minute's write.
const tokenWriteFirstTime = 10 * time.Second

// tokenWriter is this process as a metering writer: its row's id, the last
// stamp it tried and the writes whose outcome it does not know yet.
type tokenWriter struct {
	id string
	// write is Store.FlushTokenUsage; statsWrite is Store.FlushStats. Tests
	// put failing ones in their place.
	write      func(context.Context, store.TokenFlush) (store.TokenFlushResult, error)
	statsWrite func(context.Context, store.StatsFlush) (store.StatsFlushResult, error)

	// mu orders every write sharing this process's metering_writers row:
	// usage_flush, ops_statistics's quality/GPU flush, leader day roll-ups,
	// term-end flush, and process shutdown finalFlush.
	mu sync.Mutex
	// member is the cluster member this process runs on (0 on a server
	// that is no member), read at each write; it only tells rows apart.
	member    func() int64
	lastStamp int64
	// pending and pendingStats are earlier writes whose commit outcome was
	// unknown, oldest first: the next write of either kind resolves both
	// against metering_writers.last_flush_ms before advancing the stamp.
	pending      []store.PendingUsage
	pendingStats []store.PendingStats
	// pendingSince is when the oldest pending write was made; warned is
	// whether the log has said it is older than unresolvedWarnAfter.
	pendingSince time.Time
	warned       bool
	// rowSeen is whether a write succeeded since this process started, so
	// its row existed (store.TokenFlush.RowSeen).
	rowSeen bool
	// finalGivenUp is set once a requested stop gave this writer's final
	// write up as not sent (store.ErrStopWriteNotSent): the stop's later
	// final flushes do not make it again (ADR 0112 decision 9).
	finalGivenUp bool
}

func newTokenWriter(st *store.Store) *tokenWriter {
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails (crypto/rand)
	return &tokenWriter{
		id:         hex.EncodeToString(id[:]),
		write:      st.FlushTokenUsage,
		statsWrite: st.FlushStats,
		member:     func() int64 { return 0 },
	}
}

// startTokenWrites is the first write of a business start, made before the
// gateway takes requests: it registers this process's row, so an hour stays
// open until this process has written it. member names the cluster member
// for this and every later write.
func (o *opsStats) startTokenWrites(ctx context.Context, member func() int64) {
	o.tokens.mu.Lock()
	o.tokens.member = member
	o.tokens.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, tokenWriteFirstTime)
	defer cancel()
	if err := o.flushUsage(ctx, false); err != nil {
		o.log.Warn("token usage writer not registered; the next write tries again", "err", err)
	}
}

// runTokenWrites writes the token usage every usageFlushEvery until ctx
// ends; the last write, which marks the writer done, is finalFlush's.
func (o *opsStats) runTokenWrites(ctx context.Context) {
	tick := time.NewTicker(usageFlushEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if ctx.Err() != nil {
				return
			}
			if err := o.flushUsage(ctx, false); err != nil {
				o.log.Warn("token usage flush failed; kept for the next one", "err", err)
			}
		}
	}
}

// flushUsage writes the token usage delta with this process's writer row,
// empty or not. A write that failed before its commit gives its delta back
// to the accumulator; one whose outcome is unknown keeps it pending, for the
// next write to add or leave out. final marks the writer done.
func (o *opsStats) flushUsage(ctx context.Context, final bool) error {
	w := o.tokens
	w.mu.Lock()
	defer w.mu.Unlock()
	if final && w.finalGivenUp {
		return nil
	}
	started := o.now()
	delta := o.requests.TakeUsage()
	stamp := metering.NextStamp(started.UnixMilli(), w.lastStamp)
	w.lastStamp = stamp
	rows, late := len(delta), 0
	memberID := w.member()
	out, err := w.write(ctx, store.TokenFlush{
		Writer: w.id, MemberID: memberID, AtMS: started.UnixMilli(), Stamp: stamp,
		Delta: delta, Pending: w.pending, PendingStats: w.pendingStats, Final: final, RowSeen: w.rowSeen,
	})
	switch {
	case err == nil:
		w.pending, w.pendingStats, w.rowSeen = nil, nil, true
		rows, late = out.Rows, out.LateRows
		if out.Dropped > 0 {
			o.log.Warn("token usage writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.Dropped, "dropped_rows", out.DroppedRows, "requests", out.DroppedRequests,
				"recorded_hour", time.UnixMilli(out.DroppedRecordedHourMS).UTC())
		}
		if out.DroppedStats > 0 {
			o.log.Warn("statistics writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.DroppedStats, "dropped_rows", out.DroppedStatsRows)
		}
		if forgotten := out.DroppedRows + out.DroppedStatsRows; forgotten > 0 {
			o.recordDroppedForgotten(forgotten, started, memberID)
		}
	case errors.Is(err, store.ErrTokenWriteRolledBack):
		o.requests.GiveBackUsage(delta)
		if final && errors.Is(err, store.ErrStopWriteNotSent) {
			w.finalGivenUp = true
		}
	case len(delta) > 0:
		if len(w.pending) == 0 && len(w.pendingStats) == 0 {
			w.pendingSince = started
		}
		w.pending = append(w.pending, store.PendingUsage{Stamp: stamp, Delta: delta})
	}
	since := o.trackUnresolvedLocked(w)
	o.mu.Lock()
	o.last.unresolvedWrites, o.last.unresolvedSince = len(w.pending)+len(w.pendingStats), since
	o.last.flushAt, o.last.flushRows, o.last.flushMS = o.now(), rows, o.now().Sub(started).Milliseconds()
	o.last.flushErr = errText(err)
	o.last.lateRows += int64(late)
	o.mu.Unlock()
	return err
}

// flushReplicatedStats writes this member's accumulated service quality and
// GPU utilization deltas into the replicated database using the process's
// metering_writers.last_flush_ms for idempotency (ADR 0120 decision 4.4).
// A member with no deltas and no pending stats writes does nothing.
// When dropOnFail is true (leadership term ending), deltas that cannot be
// written are dropped and counted rather than accumulated indefinitely.
func (o *opsStats) flushReplicatedStats(ctx context.Context, final, dropOnFail bool) error {
	w := o.tokens
	w.mu.Lock()
	defer w.mu.Unlock()
	if final && w.finalGivenUp {
		return nil
	}
	r := o.Retention()
	q := o.requests.TakeQuality()
	if !r.Quality {
		q = nil
	}
	g := o.gpus.Take()
	if len(q) == 0 && len(g) == 0 && len(w.pendingStats) == 0 {
		return nil
	}
	var models map[rollup.GPUKey]string
	if len(g) > 0 {
		if m := o.cardModels.Load(); m != nil {
			models = *m
		}
	}
	started := o.now()
	stamp := metering.NextStamp(started.UnixMilli(), w.lastStamp)
	w.lastStamp = stamp
	memberID := w.member()
	out, err := w.statsWrite(ctx, store.StatsFlush{
		Writer: w.id, MemberID: memberID, AtMS: started.UnixMilli(), Stamp: stamp,
		Quality: q, GPUs: g, Models: models,
		PendingUsage: w.pending, PendingStats: w.pendingStats,
		Final: final, RowSeen: w.rowSeen,
	})
	switch {
	case err == nil:
		w.pending, w.pendingStats, w.rowSeen = nil, nil, true
		if out.DroppedUsage > 0 {
			o.log.Warn("token usage writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.DroppedUsage, "dropped_rows", out.DroppedUsageRows, "requests", out.DroppedUsageRequests,
				"recorded_hour", time.UnixMilli(out.DroppedRecordedHourMS).UTC())
		}
		if out.DroppedStats > 0 {
			o.log.Warn("statistics writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.DroppedStats, "dropped_rows", out.DroppedStatsRows)
		}
		if forgotten := out.DroppedUsageRows + out.DroppedStatsRows; forgotten > 0 {
			o.recordDroppedForgotten(forgotten, started, memberID)
		}
		if out.LateUsageRows > 0 {
			o.mu.Lock()
			o.last.lateRows += int64(out.LateUsageRows)
			o.mu.Unlock()
		}
	case errors.Is(err, store.ErrStatsWriteRolledBack):
		if dropOnFail {
			o.countDroppedStats(len(q)+len(g), started, memberID, err)
		} else {
			if len(q) > 0 {
				o.requests.GiveBackQuality(q)
			}
			if len(g) > 0 {
				o.gpus.GiveBack(g)
			}
		}
		if final && errors.Is(err, store.ErrStopWriteNotSent) {
			w.finalGivenUp = true
		}
	default:
		if dropOnFail {
			o.countDroppedStats(len(q)+len(g), started, memberID, err)
		} else if len(q) > 0 || len(g) > 0 {
			if len(w.pending) == 0 && len(w.pendingStats) == 0 {
				w.pendingSince = started
			}
			w.pendingStats = append(w.pendingStats, store.PendingStats{Stamp: stamp, Quality: q, GPUs: g, Models: models})
		}
	}
	since := o.trackUnresolvedLocked(w)
	o.mu.Lock()
	o.last.unresolvedWrites, o.last.unresolvedSince = len(w.pending)+len(w.pendingStats), since
	o.mu.Unlock()
	return err
}

func (o *opsStats) trackUnresolvedLocked(w *tokenWriter) time.Time {
	total := len(w.pending) + len(w.pendingStats)
	if total == 0 {
		w.pendingSince, w.warned = time.Time{}, false
		return time.Time{}
	}
	since := w.pendingSince
	if !w.warned && o.now().Sub(since) > unresolvedWarnAfter {
		w.warned = true
		o.log.Warn("statistics writes of unknown outcome are kept until a write succeeds",
			"unresolved_writes", total, "since", since.UTC())
	}
	return since
}

func (o *opsStats) countDroppedStats(rows int, at time.Time, memberID int64, err error) {
	if rows <= 0 {
		return
	}
	o.mu.Lock()
	o.last.droppedStatsRows += int64(rows)
	o.dropped.unwritten += int64(rows)
	o.mu.Unlock()
	o.log.Warn("term-end statistics delta dropped", "rows", rows, "err", err)
	o.emitDroppedStatsMetrics(at, memberID)
}

func (o *opsStats) recordDroppedForgotten(rows int, at time.Time, memberID int64) {
	if rows <= 0 {
		return
	}
	o.mu.Lock()
	o.dropped.forgotten += int64(rows)
	o.mu.Unlock()
	o.emitDroppedStatsMetrics(at, memberID)
}

// emitDroppedStatsMetrics writes cumulative gpuworks_stats_rows_dropped_total
// samples into this member's local metrics.db for any drop reason whose count
// advanced since the last emission (GWKS-1140). Because metrics.db is local to
// the member, samples are preserved even when the replicated main database has
// lost majority.
func (o *opsStats) emitDroppedStatsMetrics(at time.Time, memberID int64) {
	if o.obs == nil {
		return
	}
	var samples []proto.MetricSample
	ts := at.UnixMilli()
	addSample := func(reason string, total int64) {
		labels := map[string]string{"node": "server", "reason": reason}
		if memberID > 0 {
			labels["member"] = strconv.FormatInt(memberID, 10)
		}
		samples = append(samples, proto.MetricSample{
			Metric: metricStatsRowsDroppedTotal,
			Labels: labels,
			Value:  float64(total),
			TimeMS: ts,
		})
	}
	o.mu.Lock()
	if o.dropped.unwritten > o.dropped.emittedUnwritten {
		o.dropped.emittedUnwritten = o.dropped.unwritten
		addSample(statsDropReasonUnwritten, o.dropped.emittedUnwritten)
	}
	if o.dropped.forgotten > o.dropped.emittedForgotten {
		o.dropped.emittedForgotten = o.dropped.forgotten
		addSample(statsDropReasonForgotten, o.dropped.emittedForgotten)
	}
	o.mu.Unlock()
	if len(samples) > 0 {
		o.obs.IngestMetrics("server", samples)
	}
}
