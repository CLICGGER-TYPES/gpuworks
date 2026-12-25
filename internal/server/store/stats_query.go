package store

import (
	"context"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// Reading replicated service quality, GPU utilization and scheduling activity
// from the main database (ADR 0120 decision 4.3). Every query ranges over a
// leading primary-key or tenant-page index column and aggregates in SQL where
// possible.

func (r StatsRange) table(base string) (table, column string) {
	if r.Daily {
		return base + "_daily", "day"
	}
	return base + "_hourly", "hour_ms"
}

const statsHourSpanMS = int64(3_600_000)

func (r StatsRange) keys() []any {
	var out []any
	if r.Daily {
		for d := rollup.Day(r.From); int64(d) < r.To; d = d.Next() {
			out = append(out, int64(d))
		}
		return out
	}
	for h := r.From; h < r.To; h += statsHourSpanMS {
		out = append(out, h)
	}
	return out
}

func qualityRowsFromHourly(rows []QualityHourly) ([]QualityRow, error) {
	out := make([]QualityRow, 0, len(rows))
	for _, r := range rows {
		q, err := r.decode()
		if err != nil {
			return nil, err
		}
		out = append(out, QualityRow{
			Bucket: r.HourMS, TenantID: r.TenantID, DeploymentID: r.DeploymentID,
			PriorityClass: r.PriorityClass, Quality: q,
		})
	}
	return out, nil
}

func qualityRowsFromDaily(rows []QualityDaily) ([]QualityRow, error) {
	out := make([]QualityRow, 0, len(rows))
	for _, r := range rows {
		q, err := r.decode()
		if err != nil {
			return nil, err
		}
		out = append(out, QualityRow{
			Bucket: int64(r.Day), TenantID: r.TenantID, DeploymentID: r.DeploymentID,
			PriorityClass: r.PriorityClass, Quality: q,
		})
	}
	return out, nil
}

// QualityAcrossTenants reads every tenant's service quality rows over r,
// optionally filtered to one deployment.
func (s *Store) QualityAcrossTenants(ctx context.Context, r StatsRange, deploymentID uint) ([]QualityRow, error) {
	db := acrossTenants(s.reader().WithContext(ctx)).db
	if r.Daily {
		q := db.Model(&QualityDaily{}).Where("day >= ? AND day < ?", r.From, r.To)
		if deploymentID != 0 {
			q = q.Where("deployment_id = ?", deploymentID)
		}
		var rows []QualityDaily
		if err := q.Find(&rows).Error; err != nil {
			return nil, err
		}
		return qualityRowsFromDaily(rows)
	}
	q := db.Model(&QualityHourly{}).Where("hour_ms >= ? AND hour_ms < ?", r.From, r.To)
	if deploymentID != 0 {
		q = q.Where("deployment_id = ?", deploymentID)
	}
	var rows []QualityHourly
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	return qualityRowsFromHourly(rows)
}

func statsGPUWhere(r StatsRange, column string, f GPUFilter, nodes []string) (string, []any) {
	var clauses []string
	var args []any
	if nodes == nil {
		clauses = append(clauses, column+" >= ? AND "+column+" < ?")
		args = append(args, r.From, r.To)
	} else {
		keys := r.keys()
		clauses = append(clauses, column+" IN ("+sqlMarks(len(keys))+")", "node_uuid IN ("+sqlMarks(len(nodes))+")")
		args = append(args, keys...)
		for _, n := range nodes {
			args = append(args, n)
		}
	}
	if f.GPUModel != "" {
		clauses = append(clauses, "gpu_model = ?")
		args = append(args, f.GPUModel)
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func sqlMarks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

const gpuSelectSums = `SUM(util_sum) AS util_sum, SUM(util_n) AS util_n, MAX(util_max) AS util_max,
	SUM(mem_used_sum) AS mem_used_sum, SUM(mem_used_n) AS mem_used_n, MAX(mem_used_max) AS mem_used_max, MAX(mem_total) AS mem_total,
	SUM(power_sum) AS power_sum, SUM(power_n) AS power_n, SUM(temp_sum) AS temp_sum, SUM(temp_n) AS temp_n, MAX(temp_max) AS temp_max`

// GPUCards sums each card over r from gpu_hourly or gpu_daily.
func (s *Store) GPUCards(ctx context.Context, r StatsRange, f GPUFilter) ([]GPUCard, error) {
	if f.NodeUUIDs != nil && len(f.NodeUUIDs) == 0 {
		return nil, nil
	}
	if f.NodeUUIDs != nil && len(r.keys()) == 0 {
		return nil, nil
	}
	table, column := r.table("gpu")
	where, args := statsGPUWhere(r, column, f, f.NodeUUIDs)
	var rows []struct {
		NodeUUID string `gorm:"column:node_uuid"`
		GPUIndex int    `gorm:"column:gpu_index"`
		GPUUUID  string `gorm:"column:gpu_uuid"`
		GPUModel string `gorm:"column:gpu_model"`
		GPUStatsCounts
	}
	err := s.reader().WithContext(ctx).Raw(
		`SELECT node_uuid, gpu_index, gpu_uuid, MAX(gpu_model) AS gpu_model, `+gpuSelectSums+` FROM `+table+where+` GROUP BY node_uuid, gpu_index, gpu_uuid`,
		args...,
	).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]GPUCard, len(rows))
	for i, row := range rows {
		out[i] = GPUCard{
			NodeUUID: row.NodeUUID, GPUIndex: row.GPUIndex, GPUUUID: row.GPUUUID,
			GPUModel: row.GPUModel, GPU: row.GPUStatsCounts.Rollup(),
		}
	}
	return out, nil
}

func statsGPUSource(r StatsRange, f GPUFilter, by GPUGroupBy) (table, column, group string, err error) {
	switch by {
	case GPUByModel:
		if f.NodeUUIDs == nil {
			table, column = r.table("gpu_model")
			return table, column, "gpu_model", nil
		}
		table, column = r.table("gpu_node")
		return table, column, "gpu_model", nil
	case GPUByNode:
		table, column = r.table("gpu_node")
		return table, column, "node_uuid", nil
	case GPUByCard:
		table, column = r.table("gpu")
		return table, column, "node_uuid || '/' || gpu_index || '/' || gpu_uuid", nil
	}
	return "", "", "", fmt.Errorf("store: no GPU grouping %q", by)
}

// GPUGroups sums each model, node or card group over r.
func (s *Store) GPUGroups(ctx context.Context, r StatsRange, f GPUFilter, by GPUGroupBy) ([]GPUGroup, error) {
	if f.NodeUUIDs != nil && (len(f.NodeUUIDs) == 0 || len(r.keys()) == 0) {
		return nil, nil
	}
	table, column, group, err := statsGPUSource(r, f, by)
	if err != nil {
		return nil, err
	}
	where, args := statsGPUWhere(r, column, f, f.NodeUUIDs)
	var rows []struct {
		GroupKey string
		GPUStatsCounts
	}
	err = s.reader().WithContext(ctx).Raw(
		`SELECT `+group+` AS group_key, `+gpuSelectSums+` FROM `+table+where+` GROUP BY `+group,
		args...,
	).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]GPUGroup, len(rows))
	for i, row := range rows {
		out[i] = GPUGroup{Group: row.GroupKey, GPU: row.GPUStatsCounts.Rollup()}
	}
	return out, nil
}

// GPUHeat sums each group per bucket over r.
func (s *Store) GPUHeat(ctx context.Context, r StatsRange, f GPUFilter, by GPUGroupBy, nodes []string) ([]GPUCell, error) {
	if nodes == nil {
		nodes = f.NodeUUIDs
	}
	if nodes != nil && (len(nodes) == 0 || len(r.keys()) == 0) {
		return nil, nil
	}
	eff := f
	eff.NodeUUIDs = nodes
	table, column, group, err := statsGPUSource(r, eff, by)
	if err != nil {
		return nil, err
	}
	where, args := statsGPUWhere(r, column, f, nodes)
	var rows []struct {
		Bucket   int64
		GroupKey string
		GPUStatsCounts
	}
	err = s.reader().WithContext(ctx).Raw(
		`SELECT `+column+` AS bucket, `+group+` AS group_key, `+gpuSelectSums+` FROM `+table+where+` GROUP BY `+column+`, `+group,
		args...,
	).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]GPUCell, len(rows))
	for i, row := range rows {
		out[i] = GPUCell{Bucket: row.Bucket, Group: row.GroupKey, GPU: row.GPUStatsCounts.Rollup()}
	}
	return out, nil
}

// SchedulingReasons reads the scheduling event counts per bucket and reason
// over r.
func (s *Store) SchedulingReasons(ctx context.Context, r StatsRange) ([]SchedulingReasonRow, error) {
	table, column := r.table("sched_reason")
	var out []SchedulingReasonRow
	err := s.reader().WithContext(ctx).Raw(
		`SELECT `+column+` AS bucket, reason, events FROM `+table+` WHERE `+column+` >= ? AND `+column+` < ?`,
		r.From, r.To,
	).Scan(&out).Error
	return out, err
}

// SchedulingCards sums each card's switches over r.
func (s *Store) SchedulingCards(ctx context.Context, r StatsRange) ([]SchedulingCard, error) {
	table, column := r.table("sched_card")
	var rows []struct {
		NodeUUID string `gorm:"column:node_uuid"`
		GPUIndex int    `gorm:"column:gpu_index"`
		Switches int64  `gorm:"column:switches"`
	}
	err := s.reader().WithContext(ctx).Raw(
		`SELECT node_uuid, gpu_index, SUM(switches) AS switches FROM `+table+` WHERE `+column+` >= ? AND `+column+` < ? GROUP BY node_uuid, gpu_index`,
		r.From, r.To,
	).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]SchedulingCard, len(rows))
	for i, row := range rows {
		out[i] = SchedulingCard{NodeUUID: row.NodeUUID, GPU: row.GPUIndex, Switches: row.Switches}
	}
	return out, nil
}

// SchedulingDeploymentsAcrossTenants sums every tenant's per-deployment
// scheduling figures over r.
func (s *Store) SchedulingDeploymentsAcrossTenants(ctx context.Context, r StatsRange) ([]SchedulingDeployment, error) {
	db := acrossTenants(s.reader().WithContext(ctx)).db
	var q = db.Model(&SchedDeploymentHourly{}).Where("hour_ms >= ? AND hour_ms < ?", r.From, r.To)
	if r.Daily {
		q = db.Model(&SchedDeploymentDaily{}).Where("day >= ? AND day < ?", r.From, r.To)
	}
	var out []SchedulingDeployment
	err := q.Select("deployment_id, SUM(awake_seconds) AS awake_seconds, SUM(present_seconds) AS present_seconds, SUM(yielded) AS yielded, SUM(yielded_to) AS yielded_to, SUM(wakes) AS wakes").
		Group("deployment_id").Scan(&out).Error
	return out, err
}

// StatsRolledDays returns the days in [fromDay, toDay) recorded in
// stats_rolled_days.
func (s *Store) StatsRolledDays(ctx context.Context, fromDay, toDay rollup.Day) (map[rollup.Day]bool, error) {
	var days []int32
	err := s.reader().WithContext(ctx).Model(&StatsRolledDay{}).
		Where("day >= ? AND day < ?", int32(fromDay), int32(toDay)).Pluck("day", &days).Error
	out := make(map[rollup.Day]bool, len(days))
	for _, d := range days {
		out[rollup.Day(d)] = true
	}
	return out, err
}

// EarliestStats returns the oldest hour (Unix ms) and day (YYYYMMDD) held
// for kind in the replicated database; 0 when empty.
func (s *Store) EarliestStats(ctx context.Context, kind StatsKind) (hourMS int64, day rollup.Day, err error) {
	var h, d *int64
	switch kind {
	case StatsKindQuality:
		db := acrossTenants(s.reader().WithContext(ctx)).db
		if err := db.Model(&QualityHourly{}).Select("MIN(hour_ms)").Scan(&h).Error; err != nil {
			return 0, 0, err
		}
		if err := db.Model(&QualityDaily{}).Select("MIN(day)").Scan(&d).Error; err != nil {
			return 0, 0, err
		}
	case StatsKindGPU:
		db := s.reader().WithContext(ctx)
		if err := db.Model(&GPUHourly{}).Select("MIN(hour_ms)").Scan(&h).Error; err != nil {
			return 0, 0, err
		}
		if err := db.Model(&GPUDaily{}).Select("MIN(day)").Scan(&d).Error; err != nil {
			return 0, 0, err
		}
	case StatsKindScheduling:
		db := s.reader().WithContext(ctx)
		if err := db.Model(&SchedReasonHourly{}).Select("MIN(hour_ms)").Scan(&h).Error; err != nil {
			return 0, 0, err
		}
		if err := db.Model(&SchedReasonDaily{}).Select("MIN(day)").Scan(&d).Error; err != nil {
			return 0, 0, err
		}
	default:
		return 0, 0, fmt.Errorf("store: unknown stats kind %q", kind)
	}
	if h != nil {
		hourMS = *h
	}
	if d != nil {
		day = rollup.Day(*d)
	}
	return hourMS, day, nil
}

// StatsRowCounts returns the hourly and daily row counts of kind in the
// replicated database, for the data retention status view.
func (s *Store) StatsRowCounts(ctx context.Context, kind StatsKind) (hourly, daily int64, err error) {
	count := func(table string, tenant bool) (int64, error) {
		db := s.reader().WithContext(ctx)
		if tenant {
			db = acrossTenants(db).db
		}
		var n int64
		err := db.Table(table).Count(&n).Error
		return n, err
	}
	switch kind {
	case StatsKindQuality:
		h, err := count("quality_hourly", true)
		if err != nil {
			return 0, 0, err
		}
		d, err := count("quality_daily", true)
		return h, d, err
	case StatsKindGPU:
		for _, t := range []string{"gpu_hourly", "gpu_node_hourly", "gpu_model_hourly"} {
			n, err := count(t, false)
			if err != nil {
				return 0, 0, err
			}
			hourly += n
		}
		for _, t := range []string{"gpu_daily", "gpu_node_daily", "gpu_model_daily"} {
			n, err := count(t, false)
			if err != nil {
				return 0, 0, err
			}
			daily += n
		}
		return hourly, daily, nil
	case StatsKindScheduling:
		for _, step := range []struct {
			t      string
			tenant bool
		}{
			{"sched_reason_hourly", false}, {"sched_card_hourly", false}, {"sched_deployment_hourly", true},
		} {
			n, err := count(step.t, step.tenant)
			if err != nil {
				return 0, 0, err
			}
			hourly += n
		}
		for _, step := range []struct {
			t      string
			tenant bool
		}{
			{"sched_reason_daily", false}, {"sched_card_daily", false}, {"sched_deployment_daily", true},
		} {
			n, err := count(step.t, step.tenant)
			if err != nil {
				return 0, 0, err
			}
			daily += n
		}
		return hourly, daily, nil
	default:
		return 0, 0, fmt.Errorf("store: unknown stats kind %q", kind)
	}
}
