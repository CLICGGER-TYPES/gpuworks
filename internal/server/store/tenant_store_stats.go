package store

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// The tenant handle on replicated service quality and per-deployment
// scheduling activity (ADR 0120 decisions 4.3 and 4.4; ADR 0099 decision 6):
// every tenant's rows are written and tenant-scoped queries are read through
// its handle, while fleet-wide analytics, roll-up tenant discovery and
// retention read or delete across tenants (stats_writes.go, stats_query.go).

// statsWriteBatch bounds rows per INSERT statement, staying well below
// SQLite's bound-parameter limit.
const statsWriteBatch = 200

var qualityHourUpsert = clause.OnConflict{
	Columns: []clause.Column{{Name: "hour_ms"}, {Name: "tenant_id"}, {Name: "deployment_id"}, {Name: "priority_class"}},
	DoUpdates: clause.AssignmentColumns([]string{
		"requests", "completed", "length", "client_closed", "interrupted", "error",
		"ttft_hist", "e2e_hist", "output_tokens", "decode_ms",
	}),
}

var schedDeploymentHourUpsert = clause.OnConflict{
	Columns:   []clause.Column{{Name: "hour_ms"}, {Name: "tenant_id"}, {Name: "deployment_id"}},
	DoUpdates: clause.AssignmentColumns([]string{"awake_seconds", "present_seconds", "yielded", "yielded_to", "wakes"}),
}

var schedDeploymentHourMaxUpsert = clause.OnConflict{
	Columns: []clause.Column{{Name: "hour_ms"}, {Name: "tenant_id"}, {Name: "deployment_id"}},
	DoUpdates: clause.Assignments(map[string]any{
		"awake_seconds":   gorm.Expr("MAX(sched_deployment_hourly.awake_seconds, excluded.awake_seconds)"),
		"present_seconds": gorm.Expr("MAX(sched_deployment_hourly.present_seconds, excluded.present_seconds)"),
		"yielded":         gorm.Expr("MAX(sched_deployment_hourly.yielded, excluded.yielded)"),
		"yielded_to":      gorm.Expr("MAX(sched_deployment_hourly.yielded_to, excluded.yielded_to)"),
		"wakes":           gorm.Expr("MAX(sched_deployment_hourly.wakes, excluded.wakes)"),
	}),
}

func decodeQuality(requests, completed, length, clientClosed, interrupted, errCount int64, ttft, e2e []byte, outputTokens, decodeMS int64) (rollup.Quality, error) {
	q := rollup.Quality{
		Requests: requests, Completed: completed, Length: length,
		ClientClosed: clientClosed, Interrupted: interrupted, Error: errCount,
		OutputTokens: outputTokens, DecodeMS: decodeMS,
	}
	var err error
	if q.TTFT, err = rollup.DecodeHistogram(ttft); err != nil {
		return rollup.Quality{}, err
	}
	if q.EndToEnd, err = rollup.DecodeHistogram(e2e); err != nil {
		return rollup.Quality{}, err
	}
	return q, nil
}

func (r QualityHourly) decode() (rollup.Quality, error) {
	return decodeQuality(r.Requests, r.Completed, r.Length, r.ClientClosed, r.Interrupted, r.Error, r.TTFTHist, r.E2EHist, r.OutputTokens, r.DecodeMS)
}

func (r QualityDaily) decode() (rollup.Quality, error) {
	return decodeQuality(r.Requests, r.Completed, r.Length, r.ClientClosed, r.Interrupted, r.Error, r.TTFTHist, r.E2EHist, r.OutputTokens, r.DecodeMS)
}

func qualityHourlyFrom(hourMS int64, tenant TenantID, dep uint, class string, q rollup.Quality) QualityHourly {
	return QualityHourly{
		HourMS: hourMS, TenantID: tenant, DeploymentID: dep, PriorityClass: class,
		Requests: q.Requests, Completed: q.Completed, Length: q.Length,
		ClientClosed: q.ClientClosed, Interrupted: q.Interrupted, Error: q.Error,
		TTFTHist: q.TTFT.Encode(), E2EHist: q.EndToEnd.Encode(),
		OutputTokens: q.OutputTokens, DecodeMS: q.DecodeMS,
	}
}

func qualityDailyFrom(day int32, tenant TenantID, dep uint, class string, q rollup.Quality) QualityDaily {
	return QualityDaily{
		Day: day, TenantID: tenant, DeploymentID: dep, PriorityClass: class,
		Requests: q.Requests, Completed: q.Completed, Length: q.Length,
		ClientClosed: q.ClientClosed, Interrupted: q.Interrupted, Error: q.Error,
		TTFTHist: q.TTFT.Encode(), E2EHist: q.EndToEnd.Encode(),
		OutputTokens: q.OutputTokens, DecodeMS: q.DecodeMS,
	}
}

func compareQualityKeys(a, b rollup.QualityKey) int {
	return cmp.Or(cmp.Compare(a.HourMS, b.HourMS), cmp.Compare(a.DeploymentID, b.DeploymentID), cmp.Compare(a.PriorityClass, b.PriorityClass))
}

// addQualityHours merges delta into this tenant's quality_hourly rows in tx.
// Histograms are decoded, summed in Go, and written back with ON CONFLICT DO
// UPDATE keyed by the primary key (tenant_id included).
func (t *TenantStore) addQualityHours(tx *gorm.DB, delta map[rollup.QualityKey]rollup.Quality) error {
	if len(delta) == 0 {
		return nil
	}
	hoursSet := map[int64]bool{}
	depSet := map[uint]bool{}
	for k := range delta {
		hoursSet[k.HourMS] = true
		depSet[k.DeploymentID] = true
	}
	hours := slices.Sorted(maps.Keys(hoursSet))
	deps := slices.Sorted(maps.Keys(depSet))
	existing := map[rollup.QualityKey]rollup.Quality{}
	for start := 0; start < len(deps); start += statsWriteBatch {
		end := min(start+statsWriteBatch, len(deps))
		var rows []QualityHourly
		if err := t.mark(tx).Model(&QualityHourly{}).
			Where("tenant_id = ?", t.id).
			Where("hour_ms IN ? AND deployment_id IN ?", hours, deps[start:end]).
			Find(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			q, err := r.decode()
			if err != nil {
				return err
			}
			k := rollup.QualityKey{HourMS: r.HourMS, TenantID: uint(t.id), DeploymentID: r.DeploymentID, PriorityClass: r.PriorityClass}
			existing[k] = q
		}
	}
	keys := slices.SortedFunc(maps.Keys(delta), compareQualityKeys)
	out := make([]QualityHourly, len(keys))
	for i, k := range keys {
		merged := existing[k]
		merged.Add(delta[k])
		out[i] = qualityHourlyFrom(k.HourMS, t.id, k.DeploymentID, k.PriorityClass, merged)
	}
	return t.mark(tx).Clauses(qualityHourUpsert).CreateInBatches(&out, statsWriteBatch).Error
}

// rollupQualityDay replaces this tenant's quality_daily rows for day from its
// quality_hourly rows in [fromMS, toMS).
func (t *TenantStore) rollupQualityDay(tx *gorm.DB, day int32, fromMS, toMS int64) error {
	if err := t.mark(tx).Model(&QualityDaily{}).Where("tenant_id = ?", t.id).Where("day = ?", day).Delete(&QualityDaily{}).Error; err != nil {
		return err
	}
	var hours []QualityHourly
	if err := t.mark(tx).Model(&QualityHourly{}).
		Where("tenant_id = ?", t.id).
		Where("hour_ms >= ? AND hour_ms < ?", fromMS, toMS).
		Find(&hours).Error; err != nil {
		return err
	}
	if len(hours) == 0 {
		return nil
	}
	type dayKey struct {
		dep   uint
		class string
	}
	merged := map[dayKey]rollup.Quality{}
	for _, h := range hours {
		q, err := h.decode()
		if err != nil {
			return err
		}
		k := dayKey{h.DeploymentID, h.PriorityClass}
		cur := merged[k]
		cur.Add(q)
		merged[k] = cur
	}
	keys := slices.SortedFunc(maps.Keys(merged), func(a, b dayKey) int {
		return cmp.Or(cmp.Compare(a.dep, b.dep), cmp.Compare(a.class, b.class))
	})
	rows := make([]QualityDaily, len(keys))
	for i, k := range keys {
		rows[i] = qualityDailyFrom(day, t.id, k.dep, k.class, merged[k])
	}
	return t.mark(tx).CreateInBatches(&rows, statsWriteBatch).Error
}

// Quality reads this tenant's service quality rows over r, optionally
// filtered to one deployment, using idx_quality_*_tenant_page.
func (t *TenantStore) Quality(ctx context.Context, r StatsRange, deploymentID uint) ([]QualityRow, error) {
	db := t.reader().WithContext(ctx)
	if r.Daily {
		q := db.Model(&QualityDaily{}).Where("tenant_id = ?", t.id).Where("day >= ? AND day < ?", r.From, r.To)
		if deploymentID != 0 {
			q = q.Where("deployment_id = ?", deploymentID)
		}
		var rows []QualityDaily
		if err := q.Find(&rows).Error; err != nil {
			return nil, err
		}
		return qualityRowsFromDaily(rows)
	}
	q := db.Model(&QualityHourly{}).Where("tenant_id = ?", t.id).Where("hour_ms >= ? AND hour_ms < ?", r.From, r.To)
	if deploymentID != 0 {
		q = q.Where("deployment_id = ?", deploymentID)
	}
	var rows []QualityHourly
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	return qualityRowsFromHourly(rows)
}

func (t *TenantStore) upsertSchedDeploymentHours(tx *gorm.DB, rows []SchedDeploymentHourly, maxMerge bool) error {
	if len(rows) == 0 {
		return nil
	}
	conflict := schedDeploymentHourUpsert
	if maxMerge {
		conflict = schedDeploymentHourMaxUpsert
	}
	return t.mark(tx).Clauses(conflict).CreateInBatches(&rows, statsWriteBatch).Error
}

// rollupSchedDeploymentDay replaces this tenant's sched_deployment_daily rows
// for day from its sched_deployment_hourly rows in [fromMS, toMS).
func (t *TenantStore) rollupSchedDeploymentDay(tx *gorm.DB, day int32, fromMS, toMS int64) error {
	if err := t.mark(tx).Model(&SchedDeploymentDaily{}).Where("tenant_id = ?", t.id).Where("day = ?", day).Delete(&SchedDeploymentDaily{}).Error; err != nil {
		return err
	}
	var sums []struct {
		DeploymentID uint
		SchedDeploymentCounts
	}
	if err := t.mark(tx).Model(&SchedDeploymentHourly{}).
		Where("tenant_id = ?", t.id).
		Where("hour_ms >= ? AND hour_ms < ?", fromMS, toMS).
		Select("deployment_id, SUM(awake_seconds) AS awake_seconds, SUM(present_seconds) AS present_seconds, SUM(yielded) AS yielded, SUM(yielded_to) AS yielded_to, SUM(wakes) AS wakes").
		Group("deployment_id").Scan(&sums).Error; err != nil {
		return err
	}
	if len(sums) == 0 {
		return nil
	}
	rows := make([]SchedDeploymentDaily, len(sums))
	for i, s := range sums {
		rows[i] = SchedDeploymentDaily{
			Day: day, TenantID: t.id, DeploymentID: s.DeploymentID,
			SchedDeploymentCounts: s.SchedDeploymentCounts,
		}
	}
	return t.mark(tx).CreateInBatches(&rows, statsWriteBatch).Error
}

// SchedulingDeployments sums this tenant's per-deployment scheduling activity
// over r.
func (t *TenantStore) SchedulingDeployments(ctx context.Context, r StatsRange) ([]SchedulingDeployment, error) {
	db := t.reader().WithContext(ctx)
	var q *gorm.DB
	if r.Daily {
		q = db.Model(&SchedDeploymentDaily{}).Where("tenant_id = ?", t.id).Where("day >= ? AND day < ?", r.From, r.To)
	} else {
		q = db.Model(&SchedDeploymentHourly{}).Where("tenant_id = ?", t.id).Where("hour_ms >= ? AND hour_ms < ?", r.From, r.To)
	}
	var out []SchedulingDeployment
	err := q.Select("deployment_id, SUM(awake_seconds) AS awake_seconds, SUM(present_seconds) AS present_seconds, SUM(yielded) AS yielded, SUM(yielded_to) AS yielded_to, SUM(wakes) AS wakes").
		Group("deployment_id").Scan(&out).Error
	return out, err
}
