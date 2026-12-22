package opsstats

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

// backfillPause spaces the days of the fill, so it never competes with the
// live writers for long.
const backfillPause = 200 * time.Millisecond

// Backfill runs the one-off fill of token usage and service quality from
// before live accumulation began, out of the request log (ux.db), until done
// or ctx ends.
func (s *Service) Backfill(ctx context.Context) {
	if s.obs == nil || !s.obs.HasRequestLog() {
		return
	}
	// Ensure local stats.db quality import and its backfill-done state
	// propagate before usage_backfill decides whether to scan ux.db for
	// quality; otherwise an upgrade could import local backfilled quality
	// AND re-backfill the same pre-liveSinceMS requests from ux.db.
	qualityImportDone := s.importQualityFromLocal(ctx, s.Location(), s.now().UnixMilli())
	state, err := s.term.UsageRollupState(s.now())
	if err != nil {
		s.log.Warn("usage fill: read state", "err", err)
		return
	}
	statsState, err := s.term.StatsRollupState(ctx)
	if err != nil {
		s.log.Warn("usage fill: read stats state", "err", err)
		return
	}
	qualityThrough, qualityDone := statsState.QualityBackfillThroughMS, statsState.QualityBackfillDone
	if !qualityImportDone {
		// Defer quality backfill until local stats.db quality import settles.
		qualityDone = true
	}
	if qualityThrough == 0 && !qualityDone {
		qualityThrough = s.liveSinceMS
	}
	usageThrough, usageDone := state.BackfillThroughMS, state.BackfillDone
	if usageDone && qualityDone {
		return
	}
	days, err := s.obs.RequestDays()
	if err != nil {
		s.log.Warn("usage fill: list days", "err", err)
		return
	}
	loc := s.Location()
	filled := 0
	for i := len(days) - 1; i >= 0; i-- {
		day := days[i]
		// A day past a store's hour retention would age out before it could
		// roll up; the fill stops there.
		r := s.Retention()
		usageKept := day.StartMS >= s.now().Add(-time.Duration(r.UsageHourlyDays)*24*time.Hour).UnixMilli()
		statsKept := day.StartMS >= s.now().Add(-time.Duration(r.StatsHourlyDays)*24*time.Hour).UnixMilli()
		needUsage := !usageDone && usageKept && day.StartMS < usageThrough
		needQuality := !qualityDone && statsKept && day.StartMS < qualityThrough
		if !needUsage && !needQuality {
			continue
		}
		acc := rollup.NewRequests()
		before := max(usageThrough, qualityThrough)
		err := s.obs.ScanRequestDay(ctx, day.Name, before, func(r uxrecord.Request) error {
			end := r.ReceivedMS + int64(max(r.EndMS, 0))
			if end >= s.liveSinceMS {
				return nil // counted live
			}
			acc.ObserveWeighted(r, int64(r.Weight))
			return nil
		})
		if err != nil {
			s.log.Warn("usage fill: scan", "day", day.Name, "err", err)
			return
		}
		last := i == 0
		usage, qualityDelta := acc.TakeUsage(), acc.TakeQuality()
		touched := touchedDays(usage, qualityDelta, loc)
		if needUsage {
			if err := s.term.AddUsageBackfill(ctx, usage, day.StartMS, last); err != nil {
				s.log.Warn("usage fill: write", "day", day.Name, "err", err)
				return
			}
			usageThrough, usageDone = day.StartMS, last
		}
		if needQuality {
			if err := s.term.AddQualityBackfill(ctx, qualityDelta, day.StartMS, last); err != nil {
				s.log.Warn("usage fill: write quality", "day", day.Name, "err", err)
				return
			}
			qualityThrough, qualityDone = day.StartMS, last
		}
		today := rollup.DayOf(s.now(), loc)
		for d := range touched {
			if d < today {
				if err := s.RollupDay(ctx, d, loc, true); err != nil {
					s.log.Warn("usage fill: roll up", "day", d, "err", err)
				}
			}
		}
		filled++
		select {
		case <-ctx.Done():
			return
		case <-time.After(backfillPause):
		}
	}
	if !usageDone {
		_ = s.term.AddUsageBackfill(ctx, nil, usageThrough, true)
	}
	if !qualityDone {
		_ = s.term.AddQualityBackfill(ctx, nil, qualityThrough, true)
	}
	if filled > 0 {
		s.log.Info("filled token usage and service quality from the request log", "days", filled)
	}
}

// touchedDays are the days of loc the hours of a fill fall in.
func touchedDays(usage map[rollup.UsageKey]rollup.Usage, quality map[rollup.QualityKey]rollup.Quality, loc *time.Location) map[rollup.Day]bool {
	out := map[rollup.Day]bool{}
	for k := range usage {
		out[rollup.DayOf(time.UnixMilli(k.HourMS), loc)] = true
	}
	for k := range quality {
		out[rollup.DayOf(time.UnixMilli(k.HourMS), loc)] = true
	}
	return out
}
