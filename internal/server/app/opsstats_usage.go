package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// The leader-only maintenance of replicated long-term statistics (ADR 0120
// decisions 4.3 and 4.4):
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
// logs.db remain in opsStats.run (ops_statistics).

func (o *opsStats) runUsageMaintenance(ctx context.Context) {
	if ctx.Err() != nil {
		o.clearLeaderErrors()
		return
	}
	o.replayScheduling(ctx)

	var recomputeWG sync.WaitGroup
	recomputeWG.Add(1)
	go func() {
		defer recomputeWG.Done()
		o.recomputeSchedulingHistory(ctx)
	}()

	maintainTick := time.NewTicker(maintainEvery)
	statsTick := time.NewTicker(statsFlushEvery)
	defer maintainTick.Stop()
	defer statsTick.Stop()

	var usageThrough rollup.Day
	var retained time.Time
	force := true
	for {
		o.rollupUsageDays(ctx, &usageThrough)
		o.rollupReplicatedStatsDays(ctx)
		if force || o.now().Sub(retained) >= retainEvery {
			retained = o.now()
			o.retainReplicated(ctx)
		}
		select {
		case <-ctx.Done():
			recomputeWG.Wait()
			o.termEndFlush()
			if o.sched != nil {
				o.sched.Reset()
			}
			o.clearLeaderErrors()
			return
		case <-statsTick.C:
			o.flushScheduling(ctx, false)
		case <-maintainTick.C:
			force = false
		case <-o.usageKick:
			force = true
		}
	}
}

func (o *opsStats) clearLeaderErrors() {
	o.mu.Lock()
	o.last.usageRollupErr, o.last.usageRetainErr = "", ""
	o.mu.Unlock()
}

// termEndFlush makes one bounded final write of the in-progress scheduling
// hour and this member's accumulated quality/GPU deltas when a leadership
// term ends (ADR 0120 decision 4.4); deltas that cannot land within the
// term's final-write limit are dropped and counted.
func (o *opsStats) termEndFlush() {
	finalCtx, cancel := context.WithTimeout(context.Background(), termFinalWriteFor(cluster.ProcessStorageTier()))
	defer cancel()
	o.flushScheduling(finalCtx, true)
	if err := o.flushReplicatedStats(finalCtx, false, true); err != nil {
		o.log.Warn("term-end statistics flush failed", "err", err)
	}
}

// rollupUsageDays is rollupDays for the replicated token usage, on the
// leader. through is the term's own: a new term looks again from the
// retention's start, since another member may have led in between.
func (o *opsStats) rollupUsageDays(ctx context.Context, through *rollup.Day) {
	err := o.rollupEach(ctx, o.Retention().UsageHourlyDays, through, o.rollupUsageDay)
	o.mu.Lock()
	o.last.usageRollupErr = errText(err)
	o.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		o.log.Warn("token usage day roll-up failed", "err", err)
	}
}

// rollupReplicatedStatsDays rolls up every finished day of replicated
// quality, GPU utilization and scheduling activity still within hourly
// retention that is not marked in stats_rolled_days. Checking the ledger
// directly in one indexed range query ensures days invalidated by another
// member's local stats.db import are re-rolled on the next pass.
func (o *opsStats) rollupReplicatedStatsDays(ctx context.Context) {
	loc := o.location()
	now := o.now()
	oldest := rollup.DayOf(now.AddDate(0, 0, -o.Retention().StatsHourlyDays), loc)
	today := rollup.DayOf(now, loc)
	rolled, err := o.term.StatsRolledDays(ctx, oldest, today)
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
			if err := o.rollupReplicatedStatsDay(ctx, d, loc, true); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil && ctx.Err() == nil {
		o.mu.Lock()
		if o.last.usageRollupErr == "" {
			o.last.usageRollupErr = errText(firstErr)
		} else {
			o.last.usageRollupErr += "; statistics: " + firstErr.Error()
		}
		o.mu.Unlock()
		o.log.Warn("replicated statistics day roll-up failed", "err", firstErr)
	}
}

// rollupUsageDay rolls up one day of the replicated token usage.
func (o *opsStats) rollupUsageDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	first, _ := day.HoursOf(loc)
	usageKept := first >= o.now().Add(-time.Duration(o.Retention().UsageHourlyDays)*24*time.Hour).UnixMilli()
	if rolled, err := o.term.UsageDayRolled(ctx, day); err != nil {
		return err
	} else if usageKept && (force || !rolled) {
		if err := o.flushUsage(ctx, false); err != nil {
			return err
		}
		return o.term.RollupUsageDay(ctx, day, loc)
	}
	return nil
}

// rollupReplicatedStatsDay rolls up one day of replicated quality, GPU
// utilization and scheduling activity.
func (o *opsStats) rollupReplicatedStatsDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	first, _ := day.HoursOf(loc)
	statsKept := first >= o.now().Add(-time.Duration(o.Retention().StatsHourlyDays)*24*time.Hour).UnixMilli()
	if rolled, err := o.term.StatsDayRolled(ctx, day); err != nil {
		return err
	} else if statsKept && (force || !rolled) {
		if err := o.flushReplicatedStats(ctx, false, false); err != nil {
			return err
		}
		o.flushScheduling(ctx, false)
		return o.term.RollupStatsDay(ctx, day, loc)
	}
	return nil
}

// retainReplicated deletes aged replicated token usage and replicated
// statistics rows on the leader.
func (o *opsStats) retainReplicated(ctx context.Context) {
	r := o.Retention()
	now := o.now()
	loc := o.location()
	var errs []string
	if _, err := o.term.RetainUsage(ctx, now.Add(-time.Duration(r.UsageHourlyDays)*24*time.Hour).UnixMilli(),
		rollup.DayOf(now.AddDate(0, 0, -r.UsageDailyDays), loc)); err != nil && ctx.Err() == nil {
		errs = append(errs, "token usage: "+err.Error())
		o.log.Warn("token usage retention failed", "err", err)
	}
	if _, err := o.term.RetainStats(ctx, now.Add(-time.Duration(r.StatsHourlyDays)*24*time.Hour).UnixMilli(),
		rollup.DayOf(now.AddDate(0, 0, -r.StatsDailyDays), loc)); err != nil && ctx.Err() == nil {
		errs = append(errs, "statistics: "+err.Error())
		o.log.Warn("replicated statistics retention failed", "err", err)
	}
	if ctx.Err() != nil {
		return
	}
	o.mu.Lock()
	o.last.usageRetainErr = strings.Join(errs, "; ")
	o.mu.Unlock()
}

// retainUsage retains both replicated token usage and replicated statistics
// (kept as a helper for unit tests).
func (o *opsStats) retainUsage(ctx context.Context) {
	o.retainReplicated(ctx)
}
