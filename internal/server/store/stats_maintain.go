package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// ReplaceSchedulingHours writes hours whole in one transaction, replacing any
// scheduling rows previously written for those hour_ms buckets (ADR 0120
// decision 4.4: leader-only idempotent whole-hour replacement).
func (s *Store) ReplaceSchedulingHours(ctx context.Context, hours []SchedulingHour) error {
	if len(hours) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		hourMSList := make([]int64, len(hours))
		for i, h := range hours {
			hourMSList[i] = h.HourMS
		}
		if err := tx.Where("hour_ms IN ?", hourMSList).Delete(&SchedReasonHourly{}).Error; err != nil {
			return err
		}
		if err := tx.Where("hour_ms IN ?", hourMSList).Delete(&SchedCardHourly{}).Error; err != nil {
			return err
		}
		if err := deleteSchedDeploymentHours(tx, hourMSList); err != nil {
			return err
		}
		return s.writeSchedulingHoursTx(tx, hours, false)
	})
}

func deleteSchedDeploymentHours(tx *gorm.DB, hourMSList []int64) error {
	return acrossTenants(tx).db.Where("hour_ms IN ?", hourMSList).Delete(&SchedDeploymentHourly{}).Error
}

func (s *Store) writeSchedulingHoursTx(tx *gorm.DB, hours []SchedulingHour, maxMerge bool) error {
	var depIDs []uint
	var reasons []SchedReasonHourly
	var cards []SchedCardHourly
	for _, h := range hours {
		for _, key := range slices.Sorted(maps.Keys(h.Reasons)) {
			if n := h.Reasons[key]; n > 0 {
				reasons = append(reasons, SchedReasonHourly{HourMS: h.HourMS, Reason: key, Events: n})
			}
		}
		for _, c := range h.Cards {
			cards = append(cards, SchedCardHourly{HourMS: h.HourMS, NodeUUID: c.NodeUUID, GPUIndex: c.GPU, Switches: c.Switches})
		}
		for _, d := range h.Deployments {
			depIDs = append(depIDs, d.DeploymentID)
		}
	}
	if len(reasons) > 0 {
		conflict := clause.OnConflict{
			Columns:   []clause.Column{{Name: "hour_ms"}, {Name: "reason"}},
			DoUpdates: clause.AssignmentColumns([]string{"events"}),
		}
		if maxMerge {
			conflict.DoUpdates = clause.Assignments(map[string]any{"events": gorm.Expr("MAX(sched_reason_hourly.events, excluded.events)")})
		}
		if err := tx.Clauses(conflict).CreateInBatches(&reasons, statsWriteBatch).Error; err != nil {
			return err
		}
	}
	if len(cards) > 0 {
		conflict := clause.OnConflict{
			Columns:   []clause.Column{{Name: "hour_ms"}, {Name: "node_uuid"}, {Name: "gpu_index"}},
			DoUpdates: clause.AssignmentColumns([]string{"switches"}),
		}
		if maxMerge {
			conflict.DoUpdates = clause.Assignments(map[string]any{"switches": gorm.Expr("MAX(sched_card_hourly.switches, excluded.switches)")})
		}
		if err := tx.Clauses(conflict).CreateInBatches(&cards, statsWriteBatch).Error; err != nil {
			return err
		}
	}
	if len(depIDs) == 0 {
		return nil
	}
	tenants, err := deploymentTenantsForStats(tx, uniqueIDs(depIDs))
	if err != nil {
		return err
	}
	byTenant := map[TenantID][]SchedDeploymentHourly{}
	for _, h := range hours {
		for _, d := range h.Deployments {
			tenant := tenants[d.DeploymentID]
			if tenant == 0 {
				tenant = DefaultTenantID
			}
			byTenant[tenant] = append(byTenant[tenant], SchedDeploymentHourly{
				HourMS: h.HourMS, TenantID: tenant, DeploymentID: d.DeploymentID,
				SchedDeploymentCounts: SchedDeploymentCounts{
					AwakeSeconds: d.AwakeSeconds, PresentSeconds: d.PresentSeconds,
					Yielded: d.Yielded, YieldedTo: d.YieldedTo, Wakes: d.Wakes,
				},
			})
		}
	}
	for _, tenant := range slices.Sorted(maps.Keys(byTenant)) {
		rows := byTenant[tenant]
		slices.SortFunc(rows, func(a, b SchedDeploymentHourly) int {
			return cmp.Or(cmp.Compare(a.HourMS, b.HourMS), cmp.Compare(a.DeploymentID, b.DeploymentID))
		})
		if err := s.InTenant(tenant).upsertSchedDeploymentHours(tx, rows, maxMerge); err != nil {
			return err
		}
	}
	return nil
}

const gpuSQLSums = `SUM(util_sum), SUM(util_n), MAX(util_max), SUM(mem_used_sum), SUM(mem_used_n), MAX(mem_used_max), MAX(mem_total),
	SUM(power_sum), SUM(power_n), SUM(temp_sum), SUM(temp_n), MAX(temp_max)`

// RollupStatsDay rolls up one finished day's replicated quality, GPU
// utilization and scheduling activity rows from their hour rows, replacing
// any previous day rows, and marks day in stats_rolled_days.
func (s *Store) RollupStatsDay(ctx context.Context, day rollup.Day, loc *time.Location) error {
	from, to := day.HoursOf(loc)
	dayInt := int32(day)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, stmt := range []string{
			`DELETE FROM gpu_daily WHERE day = ?1`,
			`INSERT INTO gpu_daily (day, node_uuid, gpu_index, gpu_uuid, gpu_model, util_sum, util_n, util_max, mem_used_sum, mem_used_n, mem_used_max, mem_total, power_sum, power_n, temp_sum, temp_n, temp_max)
				SELECT ?1, node_uuid, gpu_index, gpu_uuid, MAX(gpu_model), ` + gpuSQLSums + `
				FROM gpu_hourly WHERE hour_ms >= ?2 AND hour_ms < ?3 GROUP BY node_uuid, gpu_index, gpu_uuid`,
			`DELETE FROM gpu_node_daily WHERE day = ?1`,
			`INSERT INTO gpu_node_daily (day, node_uuid, gpu_model, util_sum, util_n, util_max, mem_used_sum, mem_used_n, mem_used_max, mem_total, power_sum, power_n, temp_sum, temp_n, temp_max)
				SELECT ?1, node_uuid, gpu_model, ` + gpuSQLSums + `
				FROM gpu_node_hourly WHERE hour_ms >= ?2 AND hour_ms < ?3 GROUP BY node_uuid, gpu_model`,
			`DELETE FROM gpu_model_daily WHERE day = ?1`,
			`INSERT INTO gpu_model_daily (day, gpu_model, util_sum, util_n, util_max, mem_used_sum, mem_used_n, mem_used_max, mem_total, power_sum, power_n, temp_sum, temp_n, temp_max)
				SELECT ?1, gpu_model, ` + gpuSQLSums + `
				FROM gpu_model_hourly WHERE hour_ms >= ?2 AND hour_ms < ?3 GROUP BY gpu_model`,
			`DELETE FROM sched_reason_daily WHERE day = ?1`,
			`INSERT INTO sched_reason_daily (day, reason, events)
				SELECT ?1, reason, SUM(events) FROM sched_reason_hourly WHERE hour_ms >= ?2 AND hour_ms < ?3 GROUP BY reason`,
			`DELETE FROM sched_card_daily WHERE day = ?1`,
			`INSERT INTO sched_card_daily (day, node_uuid, gpu_index, switches)
				SELECT ?1, node_uuid, gpu_index, SUM(switches) FROM sched_card_hourly WHERE hour_ms >= ?2 AND hour_ms < ?3 GROUP BY node_uuid, gpu_index`,
		} {
			if err := tx.Exec(stmt, dayInt, from, to).Error; err != nil {
				return fmt.Errorf("roll up stats %d: %w", day, err)
			}
		}
		qTenants, sTenants, err := statsDayTenants(tx, dayInt, from, to)
		if err != nil {
			return err
		}
		for _, tenant := range qTenants {
			if err := s.InTenant(tenant).rollupQualityDay(tx, dayInt, from, to); err != nil {
				return fmt.Errorf("roll up quality %d of tenant %d: %w", day, tenant, err)
			}
		}
		for _, tenant := range sTenants {
			if err := s.InTenant(tenant).rollupSchedDeploymentDay(tx, dayInt, from, to); err != nil {
				return fmt.Errorf("roll up scheduling deployments %d of tenant %d: %w", day, tenant, err)
			}
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&StatsRolledDay{Day: dayInt}).Error
	})
}

// RollupSchedulingDay replaces only the scheduling activity day rows for day
// from their hour rows, leaving quality_daily and gpu_daily untouched (used
// when recomputing historical scheduling days that may be older than quality
// or GPU hourly retention).
func (s *Store) RollupSchedulingDay(ctx context.Context, day rollup.Day, loc *time.Location) error {
	from, to := day.HoursOf(loc)
	dayInt := int32(day)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, stmt := range []string{
			`DELETE FROM sched_reason_daily WHERE day = ?1`,
			`INSERT INTO sched_reason_daily (day, reason, events)
				SELECT ?1, reason, SUM(events) FROM sched_reason_hourly WHERE hour_ms >= ?2 AND hour_ms < ?3 GROUP BY reason`,
			`DELETE FROM sched_card_daily WHERE day = ?1`,
			`INSERT INTO sched_card_daily (day, node_uuid, gpu_index, switches)
				SELECT ?1, node_uuid, gpu_index, SUM(switches) FROM sched_card_hourly WHERE hour_ms >= ?2 AND hour_ms < ?3 GROUP BY node_uuid, gpu_index`,
		} {
			if err := tx.Exec(stmt, dayInt, from, to).Error; err != nil {
				return fmt.Errorf("roll up scheduling %d: %w", day, err)
			}
		}
		_, sTenants, err := statsDayTenants(tx, dayInt, from, to)
		if err != nil {
			return err
		}
		for _, tenant := range sTenants {
			if err := s.InTenant(tenant).rollupSchedDeploymentDay(tx, dayInt, from, to); err != nil {
				return fmt.Errorf("roll up scheduling deployments %d of tenant %d: %w", day, tenant, err)
			}
		}
		return nil
	})
}

func statsDayTenants(tx *gorm.DB, day int32, fromMS, toMS int64) (qualityTenants, schedTenants []TenantID, err error) {
	var qh, qd, sh, sd []TenantID
	across := acrossTenants(tx).db
	if err = across.Model(&QualityHourly{}).Where("hour_ms >= ? AND hour_ms < ?", fromMS, toMS).Distinct().Pluck("tenant_id", &qh).Error; err != nil {
		return nil, nil, err
	}
	if err = across.Model(&QualityDaily{}).Where("day = ?", day).Distinct().Pluck("tenant_id", &qd).Error; err != nil {
		return nil, nil, err
	}
	if err = across.Model(&SchedDeploymentHourly{}).Where("hour_ms >= ? AND hour_ms < ?", fromMS, toMS).Distinct().Pluck("tenant_id", &sh).Error; err != nil {
		return nil, nil, err
	}
	if err = across.Model(&SchedDeploymentDaily{}).Where("day = ?", day).Distinct().Pluck("tenant_id", &sd).Error; err != nil {
		return nil, nil, err
	}
	qOut := append(qh, qd...)
	slices.Sort(qOut)
	sOut := append(sh, sd...)
	slices.Sort(sOut)
	return slices.Compact(qOut), slices.Compact(sOut), nil
}

// StatsDayRolled reports whether day is recorded in stats_rolled_days.
func (s *Store) StatsDayRolled(ctx context.Context, day rollup.Day) (bool, error) {
	var n int64
	err := s.reader().WithContext(ctx).Model(&StatsRolledDay{}).Where("day = ?", int32(day)).Count(&n).Error
	return n > 0, err
}

// RetainStats deletes replicated quality, GPU and scheduling hour rows older
// than hourCutoffMS and day rows older than dayCutoff in bounded batches.
func (s *Store) RetainStats(ctx context.Context, hourCutoffMS int64, dayCutoff rollup.Day) (int64, error) {
	var total int64
	for _, step := range []struct {
		table, column string
		cutoff        int64
		tenant        bool
	}{
		{"quality_hourly", "hour_ms", hourCutoffMS, true},
		{"quality_daily", "day", int64(dayCutoff), true},
		{"sched_deployment_hourly", "hour_ms", hourCutoffMS, true},
		{"sched_deployment_daily", "day", int64(dayCutoff), true},
		{"gpu_hourly", "hour_ms", hourCutoffMS, false},
		{"gpu_node_hourly", "hour_ms", hourCutoffMS, false},
		{"gpu_model_hourly", "hour_ms", hourCutoffMS, false},
		{"gpu_daily", "day", int64(dayCutoff), false},
		{"gpu_node_daily", "day", int64(dayCutoff), false},
		{"gpu_model_daily", "day", int64(dayCutoff), false},
		{"sched_reason_hourly", "hour_ms", hourCutoffMS, false},
		{"sched_card_hourly", "hour_ms", hourCutoffMS, false},
		{"sched_reason_daily", "day", int64(dayCutoff), false},
		{"sched_card_daily", "day", int64(dayCutoff), false},
		{"stats_rolled_days", "day", int64(dayCutoff), false},
	} {
		for {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			db := s.db.WithContext(ctx)
			if step.tenant {
				db = acrossTenants(s.db).db.WithContext(ctx)
			}
			res := db.Exec(`DELETE FROM `+step.table+` WHERE rowid IN (SELECT rowid FROM `+
				step.table+` WHERE `+step.column+` < ? LIMIT ?)`, step.cutoff, usageRetainBatch)
			if res.Error != nil {
				return total, fmt.Errorf("retain %s: %w", step.table, res.Error)
			}
			total += res.RowsAffected
			if res.RowsAffected < usageRetainBatch {
				break
			}
		}
	}
	return total, nil
}

// EventRetentionCutoffHour returns the first whole UTC hour strictly after
// the effective event retention boundary (ADR 0120 decision 4.4): hours
// before it may have incomplete raw events and must not be overwritten by
// scheduling activity replay or recomputation.
func (s *Store) EventRetentionCutoffHour(ctx context.Context, now time.Time) (time.Time, error) {
	policy := s.DeploymentPolicy()
	var policyBound time.Time
	if cutoff := policy.EventRetentionCutoff(now); !cutoff.IsZero() {
		policyBound = nextWholeHour(cutoff)
	}
	var first struct {
		ID        uint
		CreatedAt time.Time
	}
	err := acrossTenants(s.reader().WithContext(ctx)).db.Model(&InstanceEvent{}).
		Select("id, created_at").Order("id ASC").Limit(1).Scan(&first).Error
	if err != nil {
		return time.Time{}, err
	}
	if first.ID == 0 {
		var seq int64
		_ = s.reader().WithContext(ctx).Raw(`SELECT seq FROM sqlite_sequence WHERE name = ?`, "instance_events").Scan(&seq).Error
		if seq > 0 {
			return nextWholeHour(now), nil
		}
		return policyBound, nil
	}
	if first.ID > 1 {
		var oldest struct {
			CreatedAt time.Time
		}
		if err := acrossTenants(s.reader().WithContext(ctx)).db.Model(&InstanceEvent{}).
			Select("created_at").Order("created_at ASC").Limit(1).Scan(&oldest).Error; err != nil {
			return time.Time{}, err
		}
		if oldest.CreatedAt.IsZero() {
			oldest.CreatedAt = first.CreatedAt
		}
		if trimBound := nextWholeHour(oldest.CreatedAt); trimBound.After(policyBound) {
			return trimBound, nil
		}
	}
	return policyBound, nil
}

func nextWholeHour(t time.Time) time.Time {
	return t.UTC().Truncate(time.Hour).Add(time.Hour)
}

// StatsRollupState reads the single replicated stats_rollup_state row,
// creating it with defaults if missing.
func (s *Store) StatsRollupState(ctx context.Context) (StatsRollupState, error) {
	var state StatsRollupState
	err := s.reader().WithContext(ctx).First(&state, 1).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return StatsRollupState{ID: 1, SchedRecomputeDone: true}, nil
	}
	return state, err
}

// MarkSchedRecomputeDone records that the one-off leader recomputation of
// scheduling activity from retained events has finished.
func (s *Store) MarkSchedRecomputeDone(ctx context.Context) error {
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"sched_recompute_done"}),
	}).Create(&StatsRollupState{ID: 1, SchedRecomputeDone: true}).Error
}
