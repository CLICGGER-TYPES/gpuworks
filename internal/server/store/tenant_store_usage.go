package store

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The tenant handle on the token usage (ADR 0099 decisions 1, 3 and 6): a
// tenant's hour and day rows are written through its handle, the hours
// added as the requests' deltas arrive and the days rolled up from the
// hours, and the API keys' usage is read in the caller's tenant. The fleet
// views of usage analytics, the roll-up's choice of tenants and retention
// read across tenants (usage_query.go, usage_stats.go).

// tenantUsageDays is db limited to the day rows of tenant.
func tenantUsageDays(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&UsageDaily{}).Where("tenant_id = ?", tenant)
}

func (t *TenantStore) usageDayRows(db *gorm.DB) *gorm.DB { return tenantUsageDays(db, t.id) }

// usageIn is db on the tenant's rows of r, by idx_usage_hourly_tenant_page
// or idx_usage_daily_tenant_page.
func (t *TenantStore) usageIn(db *gorm.DB, r usageRange) *gorm.DB {
	return r.rows(db).Where("tenant_id = ?", t.id)
}

// usageWriteBatch bounds the rows of one insert: fifteen columns a row stay
// well under SQLite's limit of bound parameters.
const usageWriteBatch = 500

// usageHourUpsert adds an hour row's counts to the row already there. Its
// conflict target is the primary key, tenant_id in it, so the row it adds
// to is always the same tenant's (ADR 0099 decision 3).
var usageHourUpsert = clause.OnConflict{
	Columns: []clause.Column{{Name: "hour_ms"}, {Name: "tenant_id"}, {Name: "api_key_id"}, {Name: "user_id"}, {Name: "deployment_id"}, {Name: "source"}},
	DoUpdates: clause.Assignments(map[string]any{
		"requests":              gorm.Expr("requests + excluded.requests"),
		"no_usage":              gorm.Expr("no_usage + excluded.no_usage"),
		"prompt_tokens":         gorm.Expr("prompt_tokens + excluded.prompt_tokens"),
		"completion_tokens":     gorm.Expr("completion_tokens + excluded.completion_tokens"),
		"reasoning_tokens":      gorm.Expr("reasoning_tokens + excluded.reasoning_tokens"),
		"reasoning_reported":    gorm.Expr("reasoning_reported + excluded.reasoning_reported"),
		"cached_tokens":         gorm.Expr("cached_tokens + excluded.cached_tokens"),
		"cache_reported":        gorm.Expr("cache_reported + excluded.cache_reported"),
		"cache_reported_prompt": gorm.Expr("cache_reported_prompt + excluded.cache_reported_prompt"),
	}),
}

// addUsageHours adds rows, every one of the tenant, to its hour rows in tx,
// a transaction the store opened for every tenant's rows of one delta.
func (t *TenantStore) addUsageHours(tx *gorm.DB, rows []UsageHourly) error {
	if len(rows) == 0 {
		return nil
	}
	return t.mark(tx).Clauses(usageHourUpsert).CreateInBatches(&rows, usageWriteBatch).Error
}

// rollupUsageDay writes the tenant's rows of day from its hours from fromMS
// up to toMS in tx, replacing those written before.
func (t *TenantStore) rollupUsageDay(tx *gorm.DB, day int32, fromMS, toMS int64) error {
	if err := t.usageDayRows(t.mark(tx)).Where("day = ?", day).Delete(&UsageDaily{}).Error; err != nil {
		return err
	}
	var sums []struct {
		APIKeyID     uint
		UserID       uint
		DeploymentID uint
		Source       uint8
		UsageCounts
	}
	if err := t.usageIn(t.mark(tx), usageHours(fromMS, toMS)).
		Select("api_key_id, user_id, deployment_id, source, " + usageSums).
		Group("api_key_id, user_id, deployment_id, source").Scan(&sums).Error; err != nil {
		return err
	}
	if len(sums) == 0 {
		return nil
	}
	rows := make([]UsageDaily, len(sums))
	for i, s := range sums {
		rows[i] = UsageDaily{Day: day, TenantID: t.id, APIKeyID: s.APIKeyID, UserID: s.UserID,
			DeploymentID: s.DeploymentID, Source: s.Source, UsageCounts: s.UsageCounts}
	}
	return t.mark(tx).CreateInBatches(&rows, usageWriteBatch).Error
}

// UsageByKey sums each of the tenant's keys' usage over the rolled-up days
// from fromDay up to toDay plus the hours from fromHourMS up to toHourMS (the
// days not rolled up yet): the API Keys page's today and last-7-days columns
// in two range reads of the tenant's rows. Another tenant's usage is never
// read, even of a key id it shares after a snapshot restore.
func (t *TenantStore) UsageByKey(ctx context.Context, fromDay, toDay int32, fromHourMS, toHourMS int64) (map[uint]UsageCounts, error) {
	out := map[uint]UsageCounts{}
	for _, r := range []usageRange{usageDays(fromDay, toDay), usageHours(fromHourMS, toHourMS)} {
		if r.from >= r.to {
			continue
		}
		var rows []struct {
			APIKeyID uint
			UsageCounts
		}
		if err := t.usageIn(t.reader().WithContext(ctx), r).Where("api_key_id <> 0").
			Select("api_key_id, " + usageSums).Group("api_key_id").Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			cur := out[row.APIKeyID]
			sum := cur.Rollup()
			sum.Add(row.UsageCounts.Rollup())
			out[row.APIKeyID] = UsageCounts(sum)
		}
	}
	return out, nil
}
