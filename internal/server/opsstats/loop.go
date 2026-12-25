package opsstats

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// Run is each member's statistics loop: imports legacy local stats.db rows
// once, flushes this member's quality/GPU deltas to the replicated store and
// card time to local stats.db, samples local card time when metering is not
// running here, and maintains local stats.db / metrics.db / logs.db.
// Leader-only scheduling activity, replicated day roll-ups and replicated
// retention run in RunUsageMaintenance (usage_rollup).
func (s *Service) Run(ctx context.Context) {
	if ctx.Err() != nil {
		s.FinalFlush()
		return
	}
	importDone := s.ImportLocalStats(ctx)
	interval := s.gpuSampleEvery()
	statsTick := time.NewTicker(statsFlushEvery)
	gpuTick := time.NewTicker(interval)
	maintainTick := time.NewTicker(maintainEvery)
	defer statsTick.Stop()
	defer gpuTick.Stop()
	defer maintainTick.Stop()
	var lastRetain time.Time
	maintain := func(force bool) {
		if !importDone {
			importDone = s.ImportLocalStats(ctx)
		}
		s.RollupDays(ctx)
		if force || s.now().Sub(lastRetain) >= retainEvery {
			lastRetain = s.now()
			s.Retain(ctx)
		}
	}
	if ctx.Err() != nil {
		s.FinalFlush()
		return
	}
	maintain(true)
	s.sampleAuditLosses(s.now())
	for {
		select {
		case <-ctx.Done():
			s.FinalFlush()
			return
		case <-statsTick.C:
			if ctx.Err() != nil {
				s.FinalFlush()
				return
			}
			if !importDone {
				importDone = s.ImportLocalStats(ctx)
			}
			if err := s.FlushStats(ctx); err != nil {
				s.log.Warn("statistics flush failed; kept for the next one", "err", err)
			}
		case at := <-gpuTick.C:
			if ctx.Err() != nil {
				s.FinalFlush()
				return
			}
			s.sampleAuditLosses(at)
			if s.meteringSamples.Load() > 0 {
				continue
			}
			if err := s.SampleGPUTime(ctx, at, interval); err != nil {
				if ctx.Err() != nil {
					s.FinalFlush()
					return
				}
				s.log.Warn("card time sample failed", "err", err)
			}
		case <-maintainTick.C:
			if ctx.Err() != nil {
				s.FinalFlush()
				return
			}
			maintain(false)
		case <-s.kick:
			if ctx.Err() != nil {
				s.FinalFlush()
				return
			}
			maintain(true)
		}
	}
}

// FinalFlush writes what accumulated when the server stops; replicated stats
// flush before the final token write so that the final token write can also
// resolve any unknown-outcome stats write and mark the writer done.
func (s *Service) FinalFlush() {
	ctx, cancel := context.WithTimeout(context.Background(), opsStatsFlushTime)
	defer cancel()
	if err := s.FlushReplicatedStats(ctx, true, false); err != nil {
		s.log.Warn("final replicated statistics flush failed", "err", err)
	}
	if err := s.FlushUsage(ctx, true); err != nil {
		s.log.Warn("final token usage flush failed", "err", err)
	}
	if err := s.FlushLocalStats(ctx); err != nil {
		s.log.Warn("final local card time flush failed", "err", err)
	}
}

// RollupDays rolls up every finished day of this member's stats.db still
// within the hour retention that is not rolled yet: yesterday once its last
// hour is flushed, and any day the server was down at the end of.
func (s *Service) RollupDays(ctx context.Context) {
	now := s.now()
	err := s.rollupEach(ctx, s.Retention().StatsHourlyDays, &s.rolledThrough, s.rollupStatsDay)
	s.mu.Lock()
	s.last.RollupAt, s.last.RollupErr = now, errText(err)
	s.mu.Unlock()
	if err != nil {
		s.log.Warn("statistics day roll-up failed", "err", err)
	}
}

// rollupEach rolls up each finished day within hourDays after *through with
// day, moving *through over the days rolled up without an error before them.
func (s *Service) rollupEach(ctx context.Context, hourDays int, through *rollup.Day, day func(context.Context, rollup.Day, *time.Location, bool) error) error {
	loc := s.Location()
	now := s.now()
	oldest := rollup.DayOf(now.AddDate(0, 0, -hourDays), loc)
	today := rollup.DayOf(now, loc)
	if *through >= oldest {
		oldest = through.Next()
	}
	var firstErr error
	for d := oldest; d < today; d = d.Next() {
		_, end := d.Bounds(loc)
		if now.UnixMilli() < end+rollupGrace.Milliseconds() {
			break
		}
		if err := day(ctx, d, loc, false); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if firstErr == nil {
			*through = d
		}
	}
	return firstErr
}

// RollupDay rolls one day up in both stores; force rolls a day again (the
// fill added hours to it).
func (s *Service) RollupDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	if err := s.RollupUsageDay(ctx, day, loc, force); err != nil {
		return err
	}
	if err := s.RollupReplicatedStatsDay(ctx, day, loc, force); err != nil {
		return err
	}
	return s.rollupStatsDay(ctx, day, loc, force)
}

// rollupStatsDay rolls up one day of this member's own stats.db (card time).
func (s *Service) rollupStatsDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	first, _ := day.HoursOf(loc)
	statsKept := first >= s.now().Add(-time.Duration(s.Retention().StatsHourlyDays)*24*time.Hour).UnixMilli()
	if rolled, err := s.stats.RolledDay(ctx, day); err != nil {
		return err
	} else if statsKept && (force || !rolled) {
		if err := s.FlushLocalStats(ctx); err != nil {
			return err
		}
		return s.stats.RollupDay(ctx, day, loc)
	}
	return nil
}

// Retain applies the data retention setting to this member's own stores;
// the replicated token usage is the leader's (RetainReplicated).
func (s *Service) Retain(ctx context.Context) {
	r := s.Retention()
	loc := s.Location()
	now := s.now()
	var errs []string
	note := func(what string, err error) {
		if err != nil && ctx.Err() == nil {
			errs = append(errs, what+": "+err.Error())
		}
	}
	_, err := s.stats.Retain(ctx, now.Add(-time.Duration(r.StatsHourlyDays)*24*time.Hour).UnixMilli(),
		rollup.DayOf(now.AddDate(0, 0, -r.StatsDailyDays), loc))
	note("statistics", err)
	if s.obs != nil {
		metricsCutoff := now.Add(-time.Duration(r.MetricsHours) * time.Hour).UnixMilli()
		logsCutoff := now.Add(-time.Duration(r.LogsHours) * time.Hour).UnixMilli()
		note("metrics", s.obs.RetainMetrics(ctx, metricsCutoff))
		note("logs", s.obs.RetainLogs(ctx, logsCutoff))
		note("observability replicas", s.obs.RetainReplicas(ctx, obsreplica.RetentionPolicy{
			MetricsCutoffMS: metricsCutoff,
			LogsCutoffMS:    logsCutoff,
			RequestMaxAge:   time.Duration(r.RequestLogDays) * 24 * time.Hour,
			RequestMaxBytes: int64(r.RequestLogMaxMB) << 20,
		}))
	}
	s.mu.Lock()
	s.last.RetainAt, s.last.RetainErr = now, strings.Join(errs, "; ")
	s.mu.Unlock()
	if len(errs) > 0 {
		s.log.Warn("data retention pass failed", "errors", strings.Join(errs, "; "))
	}
}

// Close closes stats.db once the loop has made its last flush, after one
// more for the requests the gateway finished while it closed.
func (s *Service) Close() {
	if s == nil || s.stats == nil {
		return
	}
	if s.tokens != nil {
		s.FinalFlush()
	}
	if err := s.stats.Close(); err != nil {
		if s.log != nil {
			s.log.Warn("stats.db close failed", "err", err)
		}
	}
}

// Test and diagnostic hooks used by integration tests in package app.

func (s *Service) SetClock(now func() time.Time)        { s.now = now }
func (s *Service) SetLogger(log *slog.Logger)           { s.log = log }
func (s *Service) SetLiveSinceMS(ms int64)              { s.liveSinceMS = ms }
func (s *Service) SetGPUSampleInterval(d time.Duration) { s.gpuSampleInterval = d }
func (s *Service) SetSnapshotGPUTime(fn func(context.Context) (GPUTimeSnapshot, error)) {
	s.snapshotGPUTime = fn
}
func (s *Service) SetObservability(obs Observability)   { s.obs = obs }
func (s *Service) WriterID() string                     { return s.tokens.id }
func (s *Service) MeteringSamplesActive() int32         { return s.meteringSamples.Load() }
func (s *Service) ResetMeteringMinuteKeys()             { s.minuteKeys.reset() }
func (s *Service) RolledThrough() rollup.Day            { return s.rolledThrough }
func (s *Service) RetentionKickPending() bool           { return len(s.kick) > 0 }
func (s *Service) ReplayScheduling(ctx context.Context) { s.replayScheduling(ctx) }

func (s *Service) SetMemberID(fn func() int64) {
	s.tokens.mu.Lock()
	s.tokens.member = fn
	s.tokens.mu.Unlock()
}

func (s *Service) PendingUsageCount() int {
	s.tokens.mu.Lock()
	defer s.tokens.mu.Unlock()
	return len(s.tokens.pending)
}

func (s *Service) TakeGPUs() map[rollup.GPUKey]rollup.GPU { return s.gpus.Take() }

func (s *Service) TakeGPUTimes() (map[rollup.GPUTimeKey]rollup.GPUTime, map[rollup.CapacityKey]rollup.Capacity) {
	return s.gpuTimes.Take()
}

func (s *Service) TokenWriters() (
	tokenWrite func(context.Context, TokenFlush) (TokenFlushResult, error),
	statsWrite func(context.Context, StatsFlush) (StatsFlushResult, error),
) {
	s.tokens.mu.Lock()
	defer s.tokens.mu.Unlock()
	return s.tokens.write, s.tokens.statsWrite
}

func (s *Service) SetTokenWriters(
	tokenWrite func(context.Context, TokenFlush) (TokenFlushResult, error),
	statsWrite func(context.Context, StatsFlush) (StatsFlushResult, error),
) {
	s.tokens.mu.Lock()
	defer s.tokens.mu.Unlock()
	if tokenWrite != nil {
		s.tokens.write = tokenWrite
	}
	if statsWrite != nil {
		s.tokens.statsWrite = statsWrite
	}
}
