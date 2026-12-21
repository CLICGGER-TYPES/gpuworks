package opsstats

import (
	"context"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// RunUsageMaintenance runs the leader-only maintenance of replicated long-term
// statistics (ADR 0120 decisions 4.3 and 4.4):
//
//   - at each leadership term start, replays scheduling activity from the
//     replicated event log (clamped to the event retention cutoff) and starts
//     the one-off background day-by-day history recomputation if still pending;
//   - flushes completed scheduling hours every statsFlushEvery, and flushes
//     both the in-progress scheduling hour and this member's accumulated
//     quality/GPU deltas as the term ends;
//   - rolls up finished days for replicated token usage (usage_rolled_days)
//     and replicated quality/GPU/scheduling statistics (stats_rolled_days);
//   - retains replicated token usage and replicated statistics by age.
//
// Each member's own local stats.db (analytics card time), metrics.db and
// logs.db remain in Service.Run (ops_statistics).
func (s *Service) RunUsageMaintenance(ctx context.Context) {
	if ctx.Err() != nil {
		s.clearLeaderErrors()
		return
	}
	s.replayScheduling(ctx)

	var recomputeWG sync.WaitGroup
	recomputeWG.Add(1)
	go func() {
		defer recomputeWG.Done()
		s.recomputeSchedulingHistory(ctx)
	}()

	maintainTick := time.NewTicker(maintainEvery)
	statsTick := time.NewTicker(statsFlushEvery)
	defer maintainTick.Stop()
	defer statsTick.Stop()

	var usageThrough rollup.Day
	var retained time.Time
	force := true
	for {
		s.RollupUsageDays(ctx, &usageThrough)
		s.RollupReplicatedStatsDays(ctx)
		if force || s.now().Sub(retained) >= retainEvery {
			retained = s.now()
			s.RetainReplicated(ctx)
		}
		select {
		case <-ctx.Done():
			recomputeWG.Wait()
			s.TermEndFlush()
			if s.sched != nil {
				s.sched.Reset()
			}
			s.clearLeaderErrors()
			return
		case <-statsTick.C:
			s.flushScheduling(ctx, false)
		case <-maintainTick.C:
			force = false
		case <-s.usageKick:
			force = true
		}
	}
}

func (s *Service) replayScheduling(ctx context.Context) {
	if s.sched == nil || ctx.Err() != nil {
		return
	}
	started := time.Now()
	read, dropped, err := s.sched.ReplayContext(ctx, s.now())
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("scheduling activity replay failed; it counts from now on", "err", err, "events", read)
		}
		return
	}
	s.log.Info("scheduling activity replayed", "events", read, "dropped_while_replaying", dropped, "took", time.Since(started).Round(time.Millisecond))
}

func (s *Service) recomputeSchedulingHistory(ctx context.Context) {
	if s.sched == nil || ctx.Err() != nil {
		return
	}
	if err := s.sched.RecomputeHistory(ctx, s.Location()); err != nil && ctx.Err() == nil {
		s.log.Warn("scheduling activity historical recomputation failed; the next term will retry", "err", err)
	}
}

func (s *Service) flushScheduling(ctx context.Context, final bool) {
	if s.sched == nil {
		return
	}
	if err := s.sched.Flush(ctx, final); err != nil && ctx.Err() == nil {
		s.log.Warn("scheduling activity flush failed; it is written with the next flush", "err", err)
	}
}

func (s *Service) clearLeaderErrors() {
	s.mu.Lock()
	s.last.UsageRollupErr, s.last.UsageRetainErr = "", ""
	s.mu.Unlock()
}

// TermEndFlush makes one bounded final write of the in-progress scheduling
// hour and this member's accumulated quality/GPU deltas when a leadership
// term ends (ADR 0120 decision 4.4); deltas that cannot land within the
// term's final-write limit are dropped and counted.
func (s *Service) TermEndFlush() {
	timeout := opsStatsFlushTime
	if s.termFinalWrite != nil {
		if d := s.termFinalWrite(); d > 0 {
			timeout = d
		}
	}
	finalCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	s.flushScheduling(finalCtx, true)
	if err := s.FlushReplicatedStats(finalCtx, false, true); err != nil {
		s.log.Warn("term-end statistics flush failed", "err", err)
	}
}

// RollupUsageDays is RollupDays for the replicated token usage, on the
// leader. through is the term's own: a new term looks again from the
// retention's start, since another member may have led in between.
func (s *Service) RollupUsageDays(ctx context.Context, through *rollup.Day) {
	err := s.rollupEach(ctx, s.Retention().UsageHourlyDays, through, s.RollupUsageDay)
	s.mu.Lock()
	s.last.UsageRollupErr = errText(err)
	s.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		s.log.Warn("token usage day roll-up failed", "err", err)
	}
}

// RollupReplicatedStatsDays rolls up every finished day of replicated
// quality, GPU utilization and scheduling activity still within hourly
// retention that is not marked in stats_rolled_days. Checking the ledger
// directly in one indexed range query ensures days invalidated by another
// member's local stats.db import are re-rolled on the next pass.
func (s *Service) RollupReplicatedStatsDays(ctx context.Context) {
	loc := s.Location()
	now := s.now()
	oldest := rollup.DayOf(now.AddDate(0, 0, -s.Retention().StatsHourlyDays), loc)
	today := rollup.DayOf(now, loc)
	rolled, err := s.term.StatsRolledDays(ctx, oldest, today)
	var firstErr error
	if err != nil {
		firstErr = err
	} else {
		for d := oldest; d < today; d = d.Next() {
			_, end := d.Bounds(loc)
			if now.UnixMilli() < end+rollupGrace.Milliseconds() {
				break
			}
			if rolled[d] {
				continue
			}
			if err := s.RollupReplicatedStatsDay(ctx, d, loc, true); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil && ctx.Err() == nil {
		s.mu.Lock()
		if s.last.UsageRollupErr == "" {
			s.last.UsageRollupErr = errText(firstErr)
		} else {
			s.last.UsageRollupErr += "; statistics: " + firstErr.Error()
		}
		s.mu.Unlock()
		s.log.Warn("replicated statistics day roll-up failed", "err", firstErr)
	}
}

// RollupUsageDay rolls up one day of the replicated token usage.
func (s *Service) RollupUsageDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	first, _ := day.HoursOf(loc)
	usageKept := first >= s.now().Add(-time.Duration(s.Retention().UsageHourlyDays)*24*time.Hour).UnixMilli()
	if rolled, err := s.term.UsageDayRolled(ctx, day); err != nil {
		return err
	} else if usageKept && (force || !rolled) {
		if err := s.FlushUsage(ctx, false); err != nil {
			return err
		}
		return s.term.RollupUsageDay(ctx, day, loc)
	}
	return nil
}

// RollupReplicatedStatsDay rolls up one day of replicated quality, GPU
// utilization and scheduling activity.
func (s *Service) RollupReplicatedStatsDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	first, _ := day.HoursOf(loc)
	statsKept := first >= s.now().Add(-time.Duration(s.Retention().StatsHourlyDays)*24*time.Hour).UnixMilli()
	if rolled, err := s.term.StatsDayRolled(ctx, day); err != nil {
		return err
	} else if statsKept && (force || !rolled) {
		if err := s.FlushReplicatedStats(ctx, false, false); err != nil {
			return err
		}
		s.flushScheduling(ctx, false)
		return s.term.RollupStatsDay(ctx, day, loc)
	}
	return nil
}

// RetainReplicated deletes aged replicated token usage and replicated
// statistics rows on the leader.
func (s *Service) RetainReplicated(ctx context.Context) {
	r := s.Retention()
	now := s.now()
	loc := s.Location()
	var errs []string
	if _, err := s.term.RetainUsage(ctx, now.Add(-time.Duration(r.UsageHourlyDays)*24*time.Hour).UnixMilli(),
		rollup.DayOf(now.AddDate(0, 0, -r.UsageDailyDays), loc)); err != nil && ctx.Err() == nil {
		errs = append(errs, "token usage: "+err.Error())
		s.log.Warn("token usage retention failed", "err", err)
	}
	if _, err := s.term.RetainStats(ctx, now.Add(-time.Duration(r.StatsHourlyDays)*24*time.Hour).UnixMilli(),
		rollup.DayOf(now.AddDate(0, 0, -r.StatsDailyDays), loc)); err != nil && ctx.Err() == nil {
		errs = append(errs, "statistics: "+err.Error())
		s.log.Warn("replicated statistics retention failed", "err", err)
	}
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	s.last.UsageRetainErr = strings.Join(errs, "; ")
	s.mu.Unlock()
}

// RetainUsage retains both replicated token usage and replicated statistics.
func (s *Service) RetainUsage(ctx context.Context) {
	s.RetainReplicated(ctx)
}
