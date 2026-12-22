package opsstats

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
)

// ImportLocalStats imports this member's historical service quality, GPU
// utilization and pre-cutoff scheduling activity hours from its local
// stats.db into the replicated main database once (ADR 0120 "存量与混跑"):
//
//   - quality and GPU hours are added (each member recorded only what it
//     served while leader, so summing across members is complete and order-
//     independent);
//   - scheduling hours strictly before the event retention cutoff are merged
//     by MAX across members (retained hours are recomputed by the leader from
//     instance_events instead);
//   - analytics card time (gpu_time) is never imported because every member
//     samples it locally from the replicated database.
//
// Each kind is claimed atomically inside the replicated database under this
// local file's persistent importID (stats_local_imports) before marking it
// imported in stats.db, so crashes or unknown-outcome transport errors never
// double-count and incomplete imports retry on subsequent ticks until all
// kinds succeed.
func (s *Service) ImportLocalStats(ctx context.Context) bool {
	if s.stats == nil || s.store == nil {
		return true
	}
	loc := s.Location()
	nowMS := s.now().UnixMilli()

	qDone := s.importQualityFromLocal(ctx, loc, nowMS)
	gDone := s.importGPUFromLocal(ctx, loc, nowMS)
	sDone := s.importSchedulingFromLocal(ctx, loc, nowMS)
	return qDone && gDone && sDone
}

// statsHourlyDayKept reports whether hourMS belongs to a day still inside
// replicated hourly retention (matching RollupReplicatedStatsDay's statsKept
// check), so local import never invalidates and wipes daily rows of expired
// days that will not be re-rolled.
func (s *Service) statsHourlyDayKept(hourMS int64, loc *time.Location) bool {
	day := rollup.DayOf(time.UnixMilli(hourMS), loc)
	first, _ := day.HoursOf(loc)
	cutoff := s.now().Add(-time.Duration(s.Retention().StatsHourlyDays) * 24 * time.Hour).UnixMilli()
	return first >= cutoff
}

func (s *Service) importQualityFromLocal(ctx context.Context, loc *time.Location, nowMS int64) bool {
	if s.stats == nil || s.store == nil {
		return true
	}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	done, err := s.stats.Imported(ctx, statsdb.KindQuality)
	if err != nil {
		s.log.Warn("check local quality import state failed", "err", err)
		return false
	}
	if done {
		return true
	}
	importID, err := s.stats.ImportID(ctx)
	if err != nil {
		s.log.Warn("read local import id failed", "err", err)
		return false
	}
	rawDelta, err := s.stats.ExportQualityHours(ctx)
	if err != nil {
		s.log.Warn("export local quality hours failed", "err", err)
		return false
	}
	delta := make(map[rollup.QualityKey]rollup.Quality, len(rawDelta))
	for k, v := range rawDelta {
		if s.statsHourlyDayKept(k.HourMS, loc) {
			delta[k] = v
		}
	}
	if len(delta) > 0 {
		if err := s.store.ImportStatsQuality(ctx, importID, delta, loc); err != nil {
			s.log.Warn("import local quality hours into replicated store failed", "rows", len(delta), "err", err)
			return false
		}
		s.log.Info("imported local service quality hours into replicated store", "rows", len(delta))
	}
	q, ok, err := s.stats.BackfillState(ctx, statsdb.KindQuality)
	if err != nil {
		s.log.Warn("read local quality backfill state failed", "err", err)
		return false
	}
	if ok && q.Done {
		state, err := s.store.StatsRollupState(ctx)
		if err != nil {
			s.log.Warn("read replicated stats rollup state failed", "err", err)
			return false
		}
		if !state.QualityBackfillDone {
			if err := s.store.AddQualityBackfill(ctx, nil, q.ThroughMS, true); err != nil {
				s.log.Warn("propagate local quality backfill state failed", "err", err)
				return false
			}
		}
	}
	if err := s.stats.MarkImported(ctx, statsdb.KindQuality, nowMS); err != nil {
		s.log.Warn("mark local quality imported failed", "err", err)
		return false
	}
	return true
}

func (s *Service) importGPUFromLocal(ctx context.Context, loc *time.Location, nowMS int64) bool {
	if s.stats == nil || s.store == nil {
		return true
	}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	done, err := s.stats.Imported(ctx, statsdb.KindGPU)
	if err != nil {
		s.log.Warn("check local GPU import state failed", "err", err)
		return false
	}
	if done {
		return true
	}
	importID, err := s.stats.ImportID(ctx)
	if err != nil {
		s.log.Warn("read local import id failed", "err", err)
		return false
	}
	rawDelta, models, err := s.stats.ExportGPUHours(ctx)
	if err != nil {
		s.log.Warn("export local GPU hours failed", "err", err)
		return false
	}
	delta := make(map[rollup.GPUKey]rollup.GPU, len(rawDelta))
	for k, v := range rawDelta {
		if s.statsHourlyDayKept(k.HourMS, loc) {
			delta[k] = v
		}
	}
	if len(delta) > 0 {
		if err := s.store.ImportStatsGPUs(ctx, importID, delta, models, loc); err != nil {
			s.log.Warn("import local GPU hours into replicated store failed", "rows", len(delta), "err", err)
			return false
		}
		s.log.Info("imported local GPU utilization hours into replicated store", "rows", len(delta))
	}
	if err := s.stats.MarkImported(ctx, statsdb.KindGPU, nowMS); err != nil {
		s.log.Warn("mark local GPU imported failed", "err", err)
		return false
	}
	return true
}

func (s *Service) importSchedulingFromLocal(ctx context.Context, loc *time.Location, nowMS int64) bool {
	if s.stats == nil || s.store == nil {
		return true
	}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	done, err := s.stats.Imported(ctx, statsdb.KindScheduling)
	if err != nil {
		s.log.Warn("check local scheduling import state failed", "err", err)
		return false
	}
	if done {
		return true
	}
	importID, err := s.stats.ImportID(ctx)
	if err != nil {
		s.log.Warn("read local import id failed", "err", err)
		return false
	}
	cutoff, err := s.store.EventRetentionCutoffHour(ctx, s.now())
	if err != nil {
		s.log.Warn("determine event retention cutoff for scheduling import failed", "err", err)
		return false
	}
	if !cutoff.IsZero() {
		localHours, err := s.stats.ExportSchedulingHoursBefore(ctx, cutoff.UnixMilli())
		if err != nil {
			s.log.Warn("export pre-cutoff local scheduling hours failed", "err", err)
			return false
		}
		converted := make([]SchedulingHour, 0, len(localHours))
		for _, h := range localHours {
			if !s.statsHourlyDayKept(h.HourMS, loc) {
				continue
			}
			cards := make([]SchedulingCard, len(h.Cards))
			for j, c := range h.Cards {
				cards[j] = SchedulingCard{NodeUUID: c.NodeUUID, GPU: c.GPU, Switches: c.Switches}
			}
			deps := make([]SchedulingDeployment, len(h.Deployments))
			for j, d := range h.Deployments {
				deps[j] = SchedulingDeployment{
					DeploymentID: d.DeploymentID, AwakeSeconds: d.AwakeSeconds, PresentSeconds: d.PresentSeconds,
					Yielded: d.Yielded, YieldedTo: d.YieldedTo, Wakes: d.Wakes,
				}
			}
			converted = append(converted, SchedulingHour{HourMS: h.HourMS, Reasons: h.Reasons, Cards: cards, Deployments: deps})
		}
		if len(converted) > 0 {
			if err := s.store.ImportSchedulingHoursMax(ctx, importID, converted, cutoff.UnixMilli(), loc); err != nil {
				s.log.Warn("import pre-cutoff scheduling hours into replicated store failed", "hours", len(converted), "err", err)
				return false
			}
			s.log.Info("imported pre-cutoff local scheduling activity hours into replicated store", "hours", len(converted), "cutoff", cutoff.UTC())
		}
	}
	if err := s.stats.MarkImported(ctx, statsdb.KindScheduling, nowMS); err != nil {
		s.log.Warn("mark local scheduling imported failed", "err", err)
		return false
	}
	return true
}
