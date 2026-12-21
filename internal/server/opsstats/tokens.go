package opsstats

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
)

// statsDropTracker records cumulative replicated statistics rows dropped by
// this process without writing, by reason, together with the last cumulative
// count emitted to local metrics.db so samples are written only when a counter
// advances (GWKS-1140). Guarded by Service.mu.
type statsDropTracker struct {
	unwritten        int64
	emittedUnwritten int64
	forgotten        int64
	emittedForgotten int64
}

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
	id         string
	write      func(context.Context, TokenFlush) (TokenFlushResult, error)
	statsWrite func(context.Context, StatsFlush) (StatsFlushResult, error)

	// mu orders every write sharing this process's metering_writers row:
	// usage_flush, ops_statistics's quality/GPU flush, leader day roll-ups,
	// term-end flush, and process shutdown FinalFlush.
	mu sync.Mutex
	// member is the cluster member this process runs on (0 on a server
	// that is no member), read at each write; it only tells rows apart.
	member    func() int64
	lastStamp int64
	// pending and pendingStats are earlier writes whose commit outcome was
	// unknown, oldest first: the next write of either kind resolves both
	// against metering_writers.last_flush_ms before advancing the stamp.
	pending      []PendingUsage
	pendingStats []PendingStats
	// pendingSince is when the oldest pending write was made; warned is
	// whether the log has said it is older than unresolvedWarnAfter.
	pendingSince time.Time
	warned       bool
	// rowSeen is whether a write succeeded since this process started, so
	// its row existed (TokenFlush.RowSeen).
	rowSeen bool
	// finalGivenUp is set once a requested stop gave this writer's final
	// write up as not sent (ErrStopWriteNotSent): the stop's later
	// final flushes do not make it again (ADR 0112 decision 9).
	finalGivenUp bool
}

func newTokenWriter(st TokenStore) *tokenWriter {
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails (crypto/rand)
	return &tokenWriter{
		id:         hex.EncodeToString(id[:]),
		write:      st.FlushTokenUsage,
		statsWrite: st.FlushStats,
		member:     func() int64 { return 0 },
	}
}

// StartTokenWrites is the first write of a business start, made before the
// gateway takes requests: it registers this process's row, so an hour stays
// open until this process has written it. member names the cluster member
// for this and every later write.
func (s *Service) StartTokenWrites(ctx context.Context, member func() int64) {
	s.tokens.mu.Lock()
	s.tokens.member = member
	s.tokens.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, tokenWriteFirstTime)
	defer cancel()
	if err := s.FlushUsage(ctx, false); err != nil {
		s.log.Warn("token usage writer not registered; the next write tries again", "err", err)
	}
}

// RunTokenWrites writes the token usage every usageFlushEvery until ctx
// ends; the last write, which marks the writer done, is FinalFlush's.
func (s *Service) RunTokenWrites(ctx context.Context) {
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
			if err := s.FlushUsage(ctx, false); err != nil {
				s.log.Warn("token usage flush failed; kept for the next one", "err", err)
			}
		}
	}
}

// FlushUsage writes the token usage delta with this process's writer row,
// empty or not. A write that failed before its commit gives its delta back
// to the accumulator; one whose outcome is unknown keeps it pending, for the
// next write to add or leave out. final marks the writer done.
func (s *Service) FlushUsage(ctx context.Context, final bool) error {
	w := s.tokens
	w.mu.Lock()
	defer w.mu.Unlock()
	if final && w.finalGivenUp {
		return nil
	}
	started := s.now()
	delta := s.requests.TakeUsage()
	stamp := metering.NextStamp(started.UnixMilli(), w.lastStamp)
	w.lastStamp = stamp
	rows, late := len(delta), 0
	memberID := w.member()
	out, err := w.write(ctx, TokenFlush{
		Writer: w.id, MemberID: memberID, AtMS: started.UnixMilli(), Stamp: stamp,
		Delta: delta, Pending: w.pending, PendingStats: w.pendingStats, Final: final, RowSeen: w.rowSeen,
	})
	switch {
	case err == nil:
		w.pending, w.pendingStats, w.rowSeen = nil, nil, true
		rows, late = out.Rows, out.LateRows
		if out.Dropped > 0 {
			s.log.Warn("token usage writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.Dropped, "dropped_rows", out.DroppedRows, "requests", out.DroppedRequests,
				"recorded_hour", time.UnixMilli(out.DroppedRecordedHourMS).UTC())
		}
		if out.DroppedStats > 0 {
			s.log.Warn("statistics writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.DroppedStats, "dropped_rows", out.DroppedStatsRows)
		}
		if forgotten := out.DroppedRows + out.DroppedStatsRows; forgotten > 0 {
			s.recordDroppedForgotten(forgotten, started, memberID)
		}
	case errors.Is(err, ErrTokenWriteRolledBack):
		s.requests.GiveBackUsage(delta)
		if final && errors.Is(err, ErrStopWriteNotSent) {
			w.finalGivenUp = true
		}
	case len(delta) > 0:
		if len(w.pending) == 0 && len(w.pendingStats) == 0 {
			w.pendingSince = started
		}
		w.pending = append(w.pending, PendingUsage{Stamp: stamp, Delta: delta})
	}
	since := s.trackUnresolvedLocked(w)
	s.mu.Lock()
	s.last.UnresolvedWrites, s.last.UnresolvedSince = len(w.pending)+len(w.pendingStats), since
	s.last.FlushAt, s.last.FlushRows, s.last.FlushMS = s.now(), rows, s.now().Sub(started).Milliseconds()
	s.last.FlushErr = errText(err)
	s.last.LateRows += int64(late)
	s.mu.Unlock()
	return err
}

// FlushReplicatedStats writes this member's accumulated service quality and
// GPU utilization deltas into the replicated database using the process's
// metering_writers.last_flush_ms for idempotency (ADR 0120 decision 4.4).
// A member with no deltas and no pending stats writes does nothing.
// When dropOnFail is true (leadership term ending), deltas that cannot be
// written are dropped and counted rather than accumulated indefinitely.
func (s *Service) FlushReplicatedStats(ctx context.Context, final, dropOnFail bool) error {
	w := s.tokens
	w.mu.Lock()
	defer w.mu.Unlock()
	if final && w.finalGivenUp {
		return nil
	}
	r := s.Retention()
	q := s.requests.TakeQuality()
	if !r.Quality {
		q = nil
	}
	g := s.gpus.Take()
	if len(q) == 0 && len(g) == 0 && len(w.pendingStats) == 0 {
		return nil
	}
	var models map[rollup.GPUKey]string
	if len(g) > 0 {
		if m := s.cardModels.Load(); m != nil {
			models = *m
		}
	}
	started := s.now()
	stamp := metering.NextStamp(started.UnixMilli(), w.lastStamp)
	w.lastStamp = stamp
	memberID := w.member()
	out, err := w.statsWrite(ctx, StatsFlush{
		Writer: w.id, MemberID: memberID, AtMS: started.UnixMilli(), Stamp: stamp,
		Quality: q, GPUs: g, Models: models,
		PendingUsage: w.pending, PendingStats: w.pendingStats,
		Final: final, RowSeen: w.rowSeen,
	})
	switch {
	case err == nil:
		w.pending, w.pendingStats, w.rowSeen = nil, nil, true
		if out.DroppedUsage > 0 {
			s.log.Warn("token usage writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.DroppedUsage, "dropped_rows", out.DroppedUsageRows, "requests", out.DroppedUsageRequests,
				"recorded_hour", time.UnixMilli(out.DroppedRecordedHourMS).UTC())
		}
		if out.DroppedStats > 0 {
			s.log.Warn("statistics writes of unknown outcome dropped: this writer's row was forgotten, so whether they committed cannot be told",
				"dropped_writes", out.DroppedStats, "dropped_rows", out.DroppedStatsRows)
		}
		if forgotten := out.DroppedUsageRows + out.DroppedStatsRows; forgotten > 0 {
			s.recordDroppedForgotten(forgotten, started, memberID)
		}
		if out.LateUsageRows > 0 {
			s.mu.Lock()
			s.last.LateRows += int64(out.LateUsageRows)
			s.mu.Unlock()
		}
	case errors.Is(err, ErrStatsWriteRolledBack):
		if dropOnFail {
			s.countDroppedStats(len(q)+len(g), started, memberID, err)
		} else {
			if len(q) > 0 {
				s.requests.GiveBackQuality(q)
			}
			if len(g) > 0 {
				s.gpus.GiveBack(g)
			}
		}
		if final && errors.Is(err, ErrStopWriteNotSent) {
			w.finalGivenUp = true
		}
	default:
		if dropOnFail {
			s.countDroppedStats(len(q)+len(g), started, memberID, err)
		} else if len(q) > 0 || len(g) > 0 {
			if len(w.pending) == 0 && len(w.pendingStats) == 0 {
				w.pendingSince = started
			}
			w.pendingStats = append(w.pendingStats, PendingStats{Stamp: stamp, Quality: q, GPUs: g, Models: models})
		}
	}
	since := s.trackUnresolvedLocked(w)
	s.mu.Lock()
	s.last.UnresolvedWrites, s.last.UnresolvedSince = len(w.pending)+len(w.pendingStats), since
	s.mu.Unlock()
	return err
}

func (s *Service) trackUnresolvedLocked(w *tokenWriter) time.Time {
	total := len(w.pending) + len(w.pendingStats)
	if total == 0 {
		w.pendingSince, w.warned = time.Time{}, false
		return time.Time{}
	}
	since := w.pendingSince
	if !w.warned && s.now().Sub(since) > unresolvedWarnAfter {
		w.warned = true
		s.log.Warn("statistics writes of unknown outcome are kept until a write succeeds",
			"unresolved_writes", total, "since", since.UTC())
	}
	return since
}

func (s *Service) countDroppedStats(rows int, at time.Time, memberID int64, err error) {
	if rows <= 0 {
		return
	}
	s.mu.Lock()
	s.last.DroppedStatsRows += int64(rows)
	s.dropped.unwritten += int64(rows)
	s.mu.Unlock()
	s.log.Warn("term-end statistics delta dropped", "rows", rows, "err", err)
	s.emitDroppedStatsMetrics(at, memberID)
}

func (s *Service) recordDroppedForgotten(rows int, at time.Time, memberID int64) {
	if rows <= 0 {
		return
	}
	s.mu.Lock()
	s.dropped.forgotten += int64(rows)
	s.mu.Unlock()
	s.emitDroppedStatsMetrics(at, memberID)
}

// emitDroppedStatsMetrics writes cumulative gpuworks_stats_rows_dropped_total
// samples into this member's local metrics.db for any drop reason whose count
// advanced since the last emission (GWKS-1140). Because metrics.db is local to
// the member, samples are preserved even when the replicated main database has
// lost majority.
func (s *Service) emitDroppedStatsMetrics(at time.Time, memberID int64) {
	if s.obs == nil {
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
			Metric: MetricStatsRowsDroppedTotal,
			Labels: labels,
			Value:  float64(total),
			TimeMS: ts,
		})
	}
	s.mu.Lock()
	if s.dropped.unwritten > s.dropped.emittedUnwritten {
		s.dropped.emittedUnwritten = s.dropped.unwritten
		addSample(StatsDropReasonUnwritten, s.dropped.emittedUnwritten)
	}
	if s.dropped.forgotten > s.dropped.emittedForgotten {
		s.dropped.emittedForgotten = s.dropped.forgotten
		addSample(StatsDropReasonForgotten, s.dropped.emittedForgotten)
	}
	s.mu.Unlock()
	if len(samples) > 0 {
		s.obs.IngestMetrics("server", samples)
	}
}
