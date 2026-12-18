package store

import "gorm.io/gorm"

// addReplicatedStatsRollup is migration 327 (ADR 0120 decisions 4.3 and 4.4):
// it creates the replicated hourly and daily tables for service quality, GPU
// utilization and scheduling activity, together with their day-rollup ledger
// and backfill/recomputation state row. Every step is idempotent.
func addReplicatedStatsRollup(db *gorm.DB) error {
	if err := db.AutoMigrate(
		&QualityHourly{}, &QualityDaily{},
		&GPUHourly{}, &GPUDaily{},
		&GPUNodeHourly{}, &GPUNodeDaily{},
		&GPUModelHourly{}, &GPUModelDaily{},
		&SchedReasonHourly{}, &SchedReasonDaily{},
		&SchedCardHourly{}, &SchedCardDaily{},
		&SchedDeploymentHourly{}, &SchedDeploymentDaily{},
		&StatsRolledDay{}, &StatsRollupState{}, &StatsLocalImport{},
	); err != nil {
		return err
	}
	// A fresh database (no prior instance events) has nothing historical to
	// recompute; an upgraded database with existing events leaves
	// sched_recompute_done false so the leader recomputes retained hours
	// day-by-day in the background (ADR 0120 "存量与混跑").
	recomputeDone := true
	if db.Migrator().HasTable(&InstanceEvent{}) {
		var hasAny int
		if err := db.Raw(`SELECT 1 FROM instance_events LIMIT 1`).Scan(&hasAny).Error; err != nil {
			return err
		}
		if hasAny == 1 {
			recomputeDone = false
		}
	}
	// On an upgraded database where token usage backfill already finished,
	// service quality was backfilled into the member's local stats.db and
	// will arrive through one-time local import; seed quality_backfill_done
	// so usage_backfill cannot race ahead and double-count pre-liveSinceMS
	// requests from ux.db.
	var qualityBackfillThrough int64
	var qualityBackfillDone bool
	if db.Migrator().HasTable(&UsageRollupState{}) {
		var uState UsageRollupState
		if err := db.Where("id = 1").Limit(1).Find(&uState).Error; err != nil {
			return err
		}
		if uState.BackfillDone {
			qualityBackfillThrough = uState.BackfillThroughMS
			qualityBackfillDone = true
		}
	}
	return db.Exec(
		`INSERT OR IGNORE INTO stats_rollup_state (id, quality_backfill_through_ms, quality_backfill_done, sched_recompute_done, sched_merged_before_ms) VALUES (1, ?, ?, ?, 0)`,
		qualityBackfillThrough, qualityBackfillDone, recomputeDone,
	).Error
}
