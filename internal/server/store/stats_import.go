package store

import (
	"context"
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// One-time import of historical statistics from a member's legacy local
// stats.db into the replicated main database (ADR 0120 "存量与混跑"). Each
// import carries the local file's persistent importID and atomically inserts
// (importID, kind) into stats_local_imports inside the same transaction so
// crashes or unknown-outcome transport errors never double-count. Touching a
// previously rolled day deletes both its stats_rolled_days mark and stale
// daily rows for that kind so analytics reads never mix stale daily and new
// hourly rows before the leader re-rolls the day.

func claimLocalImportTx(tx *gorm.DB, importID string, kind StatsKind, atMS int64) (claimed bool, err error) {
	if importID == "" {
		return true, nil
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&StatsLocalImport{
		ImportID:     importID,
		Kind:         string(kind),
		ImportedAtMS: atMS,
	})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// ImportStatsQuality adds historical quality hours imported from a member's
// local stats.db (commutative across members), deletes stale quality_daily
// rows and clears stats_rolled_days for touched days so the leader re-rolls
// them. When importID was already imported for StatsKindQuality, it is a
// no-op.
func (s *Store) ImportStatsQuality(ctx context.Context, importID string, delta map[rollup.QualityKey]rollup.Quality, loc *time.Location) error {
	if len(delta) == 0 {
		return nil
	}
	atMS := time.Now().UTC().UnixMilli()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claimed, err := claimLocalImportTx(tx, importID, StatsKindQuality, atMS)
		if err != nil || !claimed {
			return err
		}
		tenantOf, err := qualityBackfillTenants(tx, delta)
		if err != nil {
			return err
		}
		if err := s.addQualityTx(tx, delta, tenantOf); err != nil {
			return err
		}
		return invalidateRolledDays(tx, qualityDays(delta, loc))
	})
}

// ImportStatsGPUs adds historical GPU hours imported from a member's local
// stats.db (commutative across members), deletes stale daily rows and clears
// stats_rolled_days for touched days so the leader re-rolls them. When
// importID was already imported for StatsKindGPU, it is a no-op.
func (s *Store) ImportStatsGPUs(ctx context.Context, importID string, delta map[rollup.GPUKey]rollup.GPU, models map[rollup.GPUKey]string, loc *time.Location) error {
	if len(delta) == 0 {
		return nil
	}
	atMS := time.Now().UTC().UnixMilli()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claimed, err := claimLocalImportTx(tx, importID, StatsKindGPU, atMS)
		if err != nil || !claimed {
			return err
		}
		if err := addGPUsTx(tx, delta, models); err != nil {
			return err
		}
		return invalidateRolledDays(tx, gpuDays(delta, loc))
	})
}

// ImportSchedulingHoursMax merges pre-cutoff scheduling hours imported from a
// member's local stats.db using MAX per metric (order-independent across
// members), records mergedBeforeMS in stats_rollup_state, deletes stale daily
// rows and clears stats_rolled_days for touched days so the leader re-rolls
// them. When importID was already imported for StatsKindScheduling, it is a
// no-op.
func (s *Store) ImportSchedulingHoursMax(ctx context.Context, importID string, hours []SchedulingHour, mergedBeforeMS int64, loc *time.Location) error {
	if len(hours) == 0 {
		return nil
	}
	if loc == nil {
		loc = time.UTC
	}
	atMS := time.Now().UTC().UnixMilli()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claimed, err := claimLocalImportTx(tx, importID, StatsKindScheduling, atMS)
		if err != nil || !claimed {
			return err
		}
		if err := s.writeSchedulingHoursTx(tx, hours, true); err != nil {
			return err
		}
		if mergedBeforeMS > 0 {
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "id"}},
				DoUpdates: clause.Assignments(map[string]any{
					"sched_merged_before_ms": gorm.Expr("MAX(stats_rollup_state.sched_merged_before_ms, excluded.sched_merged_before_ms)"),
				}),
			}).Create(&StatsRollupState{ID: 1, SchedMergedBeforeMS: mergedBeforeMS}).Error; err != nil {
				return err
			}
		}
		seen := map[int32]bool{}
		for _, h := range hours {
			seen[int32(rollup.DayOf(time.UnixMilli(h.HourMS), loc))] = true
		}
		return invalidateRolledDays(tx, slices.Sorted(maps.Keys(seen)))
	})
}

func deleteQualityDailyDays(tx *gorm.DB, days []int32) error {
	if len(days) == 0 {
		return nil
	}
	return acrossTenants(tx).db.Where("day IN ?", days).Delete(&QualityDaily{}).Error
}

func deleteSchedDeploymentDailyDays(tx *gorm.DB, days []int32) error {
	if len(days) == 0 {
		return nil
	}
	return acrossTenants(tx).db.Where("day IN ?", days).Delete(&SchedDeploymentDaily{}).Error
}

func qualityDays(delta map[rollup.QualityKey]rollup.Quality, loc *time.Location) []int32 {
	if loc == nil {
		loc = time.UTC
	}
	seen := map[int32]bool{}
	for k := range delta {
		seen[int32(rollup.DayOf(time.UnixMilli(k.HourMS), loc))] = true
	}
	return slices.Sorted(maps.Keys(seen))
}

func gpuDays(delta map[rollup.GPUKey]rollup.GPU, loc *time.Location) []int32 {
	if loc == nil {
		loc = time.UTC
	}
	seen := map[int32]bool{}
	for k := range delta {
		seen[int32(rollup.DayOf(time.UnixMilli(k.HourMS), loc))] = true
	}
	return slices.Sorted(maps.Keys(seen))
}

// invalidateRolledDays clears stats_rolled_days AND every daily table
// governed by stats_rolled_days for days, so cross-kind analytics queries
// never double-count stale daily rows alongside hourly rows before the leader
// re-rolls those days.
func invalidateRolledDays(tx *gorm.DB, days []int32) error {
	if len(days) == 0 {
		return nil
	}
	if err := deleteQualityDailyDays(tx, days); err != nil {
		return err
	}
	if err := deleteSchedDeploymentDailyDays(tx, days); err != nil {
		return err
	}
	for _, model := range []any{
		&GPUDaily{}, &GPUNodeDaily{}, &GPUModelDaily{},
		&SchedReasonDaily{}, &SchedCardDaily{},
		&StatsRolledDay{},
	} {
		if err := tx.Where("day IN ?", days).Delete(model).Error; err != nil {
			return err
		}
	}
	return nil
}
