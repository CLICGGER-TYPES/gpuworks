package app

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// importLocalStats imports this member's historical service quality, GPU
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
func (o *opsStats) importLocalStats(ctx context.Context) bool {
	if o.stats == nil || o.store == nil {
		return true
	}
	loc := o.location()
	nowMS := o.now().UnixMilli()

	qDone := o.importQualityFromLocal(ctx, loc, nowMS)
	gDone := o.importGPUFromLocal(ctx, loc, nowMS)
	sDone := o.importSchedulingFromLocal(ctx, loc, nowMS)
	return qDone && gDone && sDone
}

// statsHourlyDayKept reports whether hourMS belongs to a day still inside
// replicated hourly retention (matching rollupReplicatedStatsDay's statsKept
// check), so local import never invalidates and wipes daily rows of expired
// days that will not be re-rolled.
func (o *opsStats) statsHourlyDayKept(hourMS int64, loc *time.Location) bool {
	day := rollup.DayOf(time.UnixMilli(hourMS), loc)
	first, _ := day.HoursOf(loc)
	cutoff := o.now().Add(-time.Duration(o.Retention().StatsHourlyDays) * 24 * time.Hour).UnixMilli()
	return first >= cutoff
}

func (o *opsStats) importQualityFromLocal(ctx context.Context, loc *time.Location, nowMS int64) bool {
	if o.stats == nil || o.store == nil {
		return true
	}
	o.importMu.Lock()
	defer o.importMu.Unlock()
	done, err := o.stats.Imported(ctx, statsdb.KindQuality)
	if err != nil {
		o.log.Warn("check local quality import state failed", "err", err)
		return false
	}
	if done {
		return true
	}
	importID, err := o.stats.ImportID(ctx)
	if err != nil {
		o.log.Warn("read local import id failed", "err", err)
		return false
	}
	rawDelta, err := o.stats.ExportQualityHours(ctx)
	if err != nil {
		o.log.Warn("export local quality hours failed", "err", err)
		return false
	}
	delta := make(map[rollup.QualityKey]rollup.Quality, len(rawDelta))
	for k, v := range rawDelta {
		if o.statsHourlyDayKept(k.HourMS, loc) {
			delta[k] = v
		}
	}
	if len(delta) > 0 {
		if err := o.store.ImportStatsQuality(ctx, importID, delta, loc); err != nil {
			o.log.Warn("import local quality hours into replicated store failed", "rows", len(delta), "err", err)
			return false
		}
		o.log.Info("imported local service quality hours into replicated store", "rows", len(delta))
	}
	q, ok, err := o.stats.BackfillState(ctx, statsdb.KindQuality)
	if err != nil {
		o.log.Warn("read local quality backfill state failed", "err", err)
		return false
	}
	if ok && q.Done {
		state, err := o.store.StatsRollupState(ctx)
		if err != nil {
			o.log.Warn("read replicated stats rollup state failed", "err", err)
			return false
		}
		if !state.QualityBackfillDone {
			if err := o.store.AddQualityBackfill(ctx, nil, q.ThroughMS, true); err != nil {
				o.log.Warn("propagate local quality backfill state failed", "err", err)
				return false
			}
		}
	}
	if err := o.stats.MarkImported(ctx, statsdb.KindQuality, nowMS); err != nil {
		o.log.Warn("mark local quality imported failed", "err", err)
		return false
	}
	return true
}

func (o *opsStats) importGPUFromLocal(ctx context.Context, loc *time.Location, nowMS int64) bool {
	if o.stats == nil || o.store == nil {
		return true
	}
	o.importMu.Lock()
	defer o.importMu.Unlock()
	done, err := o.stats.Imported(ctx, statsdb.KindGPU)
	if err != nil {
		o.log.Warn("check local GPU import state failed", "err", err)
		return false
	}
	if done {
		return true
	}
	importID, err := o.stats.ImportID(ctx)
	if err != nil {
		o.log.Warn("read local import id failed", "err", err)
		return false
	}
	rawDelta, models, err := o.stats.ExportGPUHours(ctx)
	if err != nil {
		o.log.Warn("export local GPU hours failed", "err", err)
		return false
	}
	delta := make(map[rollup.GPUKey]rollup.GPU, len(rawDelta))
	for k, v := range rawDelta {
		if o.statsHourlyDayKept(k.HourMS, loc) {
			delta[k] = v
		}
	}
	if len(delta) > 0 {
		if err := o.store.ImportStatsGPUs(ctx, importID, delta, models, loc); err != nil {
			o.log.Warn("import local GPU hours into replicated store failed", "rows", len(delta), "err", err)
			return false
		}
		o.log.Info("imported local GPU utilization hours into replicated store", "rows", len(delta))
	}
	if err := o.stats.MarkImported(ctx, statsdb.KindGPU, nowMS); err != nil {
		o.log.Warn("mark local GPU imported failed", "err", err)
		return false
	}
	return true
}

func (o *opsStats) importSchedulingFromLocal(ctx context.Context, loc *time.Location, nowMS int64) bool {
	if o.stats == nil || o.store == nil {
		return true
	}
	o.importMu.Lock()
	defer o.importMu.Unlock()
	done, err := o.stats.Imported(ctx, statsdb.KindScheduling)
	if err != nil {
		o.log.Warn("check local scheduling import state failed", "err", err)
		return false
	}
	if done {
		return true
	}
	importID, err := o.stats.ImportID(ctx)
	if err != nil {
		o.log.Warn("read local import id failed", "err", err)
		return false
	}
	cutoff, err := o.store.EventRetentionCutoffHour(ctx, o.now())
	if err != nil {
		o.log.Warn("determine event retention cutoff for scheduling import failed", "err", err)
		return false
	}
	if !cutoff.IsZero() {
		localHours, err := o.stats.ExportSchedulingHoursBefore(ctx, cutoff.UnixMilli())
		if err != nil {
			o.log.Warn("export pre-cutoff local scheduling hours failed", "err", err)
			return false
		}
		converted := make([]store.SchedulingHour, 0, len(localHours))
		for _, h := range localHours {
			if !o.statsHourlyDayKept(h.HourMS, loc) {
				continue
			}
			cards := make([]store.SchedulingCard, len(h.Cards))
			for j, c := range h.Cards {
				cards[j] = store.SchedulingCard{NodeUUID: c.NodeUUID, GPU: c.GPU, Switches: c.Switches}
			}
			deps := make([]store.SchedulingDeployment, len(h.Deployments))
			for j, d := range h.Deployments {
				deps[j] = store.SchedulingDeployment{
					DeploymentID: d.DeploymentID, AwakeSeconds: d.AwakeSeconds, PresentSeconds: d.PresentSeconds,
					Yielded: d.Yielded, YieldedTo: d.YieldedTo, Wakes: d.Wakes,
				}
			}
			converted = append(converted, store.SchedulingHour{HourMS: h.HourMS, Reasons: h.Reasons, Cards: cards, Deployments: deps})
		}
		if len(converted) > 0 {
			if err := o.store.ImportSchedulingHoursMax(ctx, importID, converted, cutoff.UnixMilli(), loc); err != nil {
				o.log.Warn("import pre-cutoff scheduling hours into replicated store failed", "hours", len(converted), "err", err)
				return false
			}
			o.log.Info("imported pre-cutoff local scheduling activity hours into replicated store", "hours", len(converted), "cutoff", cutoff.UTC())
		}
	}
	if err := o.stats.MarkImported(ctx, statsdb.KindScheduling, nowMS); err != nil {
		o.log.Warn("mark local scheduling imported failed", "err", err)
		return false
	}
	return true
}
