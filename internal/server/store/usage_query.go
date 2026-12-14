package store

import (
	"context"

	"gorm.io/gorm"
)

// Reading the token usage back for usage analytics. Every query ranges
// over the primary key (hour_ms or day first), filtered by key over the key
// index, or for one tenant over its tenant index, and aggregates in SQL, so
// its cost is the rows in range, never the table.

// UsageFilter narrows a usage query; zero values do not filter.
type UsageFilter struct {
	DeploymentID uint
	// APIKeyID filters by key; KeylessOnly asks for the requests without one
	// (APIKeyID 0) instead.
	APIKeyID    uint
	KeylessOnly bool
	// Source is 1 + uxrecord.Source to filter by it, 0 for both.
	Source uint8
}

func (f UsageFilter) where(db *gorm.DB) *gorm.DB {
	if f.DeploymentID != 0 {
		db = db.Where("deployment_id = ?", f.DeploymentID)
	}
	switch {
	case f.KeylessOnly:
		db = db.Where("api_key_id = 0")
	case f.APIKeyID != 0:
		db = db.Where("api_key_id = ?", f.APIKeyID)
	}
	if f.Source != 0 {
		db = db.Where("source = ?", f.Source-1)
	}
	return db
}

const usageSums = `SUM(requests) AS requests, SUM(no_usage) AS no_usage, SUM(prompt_tokens) AS prompt_tokens,
	SUM(completion_tokens) AS completion_tokens, SUM(reasoning_tokens) AS reasoning_tokens,
	SUM(reasoning_reported) AS reasoning_reported, SUM(cached_tokens) AS cached_tokens,
	SUM(cache_reported) AS cache_reported, SUM(cache_reported_prompt) AS cache_reported_prompt`

// UsageBucket is the usage of one hour or day, every row in it summed.
type UsageBucket struct {
	// Bucket is hour_ms for hours, the YYYYMMDD day for days.
	Bucket int64
	UsageCounts
}

// UsageGroup is the usage of one key x user x deployment x source over a
// range, with the first and last bucket it was used in.
type UsageGroup struct {
	APIKeyID     uint
	UserID       uint
	DeploymentID uint
	Source       uint8
	FirstBucket  int64
	LastBucket   int64
	UsageCounts
}

// usageRange is the hour or the day table and the bounds of its first key
// column.
type usageRange struct {
	daily    bool
	column   string
	from, to int64
}

// usageHours are the hour table's rows from fromMS up to toMS.
func usageHours(fromMS, toMS int64) usageRange {
	return usageRange{column: "hour_ms", from: fromMS, to: toMS}
}

// usageDays are the day table's rows from fromDay up to toDay (YYYYMMDD,
// toDay excluded).
func usageDays(fromDay, toDay int32) usageRange {
	return usageRange{daily: true, column: "day", from: int64(fromDay), to: int64(toDay)}
}

// rows is db on the range's rows, every tenant's: the caller starts db on a
// handle, and a tenant handle adds its tenant (TenantStore.usageIn).
func (r usageRange) rows(db *gorm.DB) *gorm.DB {
	if r.daily {
		db = db.Model(&UsageDaily{})
	} else {
		db = db.Model(&UsageHourly{})
	}
	return db.Where(r.column+" >= ? AND "+r.column+" < ?", r.from, r.to)
}

// The fleet views of usage analytics (GET /api/v1/analytics/usage and the
// card time's tokens) read every tenant's usage through the cross-tenant
// handle (ADR 0094 decision 5, kind 1): ADR 0099 decision 6 moves only the
// API keys' usage (TenantStore.UsageByKey) to the tenant handle.

func (s *Store) usageBucketsAcrossTenants(ctx context.Context, r usageRange, f UsageFilter) ([]UsageBucket, error) {
	var out []UsageBucket
	q := f.where(r.rows(acrossTenants(s.reader().WithContext(ctx)).db)).
		Select(r.column + " AS bucket, " + usageSums).Group(r.column).Order(r.column)
	err := q.Scan(&out).Error
	return out, err
}

func (s *Store) usageGroupsAcrossTenants(ctx context.Context, r usageRange, f UsageFilter) ([]UsageGroup, error) {
	var out []UsageGroup
	q := f.where(r.rows(acrossTenants(s.reader().WithContext(ctx)).db)).
		Select("api_key_id, user_id, deployment_id, source, MIN(" + r.column + ") AS first_bucket, MAX(" + r.column + ") AS last_bucket, " + usageSums).
		Group("api_key_id, user_id, deployment_id, source")
	err := q.Scan(&out).Error
	return out, err
}

// UsageHourBucketsAcrossTenants sums every tenant's hours from fromMS up to
// toMS, one bucket an hour.
func (s *Store) UsageHourBucketsAcrossTenants(ctx context.Context, fromMS, toMS int64, f UsageFilter) ([]UsageBucket, error) {
	return s.usageBucketsAcrossTenants(ctx, usageHours(fromMS, toMS), f)
}

// UsageDayBucketsAcrossTenants sums every tenant's rolled-up days from
// fromDay up to toDay.
func (s *Store) UsageDayBucketsAcrossTenants(ctx context.Context, fromDay, toDay int32, f UsageFilter) ([]UsageBucket, error) {
	return s.usageBucketsAcrossTenants(ctx, usageDays(fromDay, toDay), f)
}

// UsageHourGroupsAcrossTenants sums each key x user x deployment x source
// over every tenant's hours from fromMS up to toMS.
func (s *Store) UsageHourGroupsAcrossTenants(ctx context.Context, fromMS, toMS int64, f UsageFilter) ([]UsageGroup, error) {
	return s.usageGroupsAcrossTenants(ctx, usageHours(fromMS, toMS), f)
}

// UsageDayGroupsAcrossTenants is UsageHourGroupsAcrossTenants over rolled-up
// days.
func (s *Store) UsageDayGroupsAcrossTenants(ctx context.Context, fromDay, toDay int32, f UsageFilter) ([]UsageGroup, error) {
	return s.usageGroupsAcrossTenants(ctx, usageDays(fromDay, toDay), f)
}

// UsageRolledDays are the days from fromDay up to toDay that are rolled up.
func (s *Store) UsageRolledDays(ctx context.Context, fromDay, toDay int32) (map[int32]bool, error) {
	var days []int32
	err := s.reader().WithContext(ctx).Model(&UsageRolledDay{}).
		Where("day >= ? AND day < ?", fromDay, toDay).Pluck("day", &days).Error
	out := make(map[int32]bool, len(days))
	for _, d := range days {
		out[d] = true
	}
	return out, err
}

// UsageEarliestAcrossTenants is the oldest hour (Unix ms) and day
// (YYYYMMDD) the usage of every tenant holds; 0 when that table is empty.
func (s *Store) UsageEarliestAcrossTenants(ctx context.Context) (hourMS int64, day int32, err error) {
	db := acrossTenants(s.reader().WithContext(ctx)).db
	var h, d *int64
	if err := db.Model(&UsageHourly{}).Select("MIN(hour_ms)").Scan(&h).Error; err != nil {
		return 0, 0, err
	}
	if err := db.Model(&UsageDaily{}).Select("MIN(day)").Scan(&d).Error; err != nil {
		return 0, 0, err
	}
	if h != nil {
		hourMS = *h
	}
	if d != nil {
		day = int32(*d)
	}
	return hourMS, day, nil
}

// UsageByDeploymentAcrossTenants sums each deployment's usage over every
// tenant's hours from fromMS up to toMS: the card time's tokens, without the
// per-key groups.
func (s *Store) UsageByDeploymentAcrossTenants(ctx context.Context, fromMS, toMS int64, f UsageFilter) (map[uint]UsageCounts, error) {
	return s.usageByDeploymentAcrossTenants(ctx, usageHours(fromMS, toMS), f)
}

// UsageDayByDeploymentAcrossTenants is UsageByDeploymentAcrossTenants over
// rolled-up days.
func (s *Store) UsageDayByDeploymentAcrossTenants(ctx context.Context, fromDay, toDay int32, f UsageFilter) (map[uint]UsageCounts, error) {
	return s.usageByDeploymentAcrossTenants(ctx, usageDays(fromDay, toDay), f)
}

func (s *Store) usageByDeploymentAcrossTenants(ctx context.Context, r usageRange, f UsageFilter) (map[uint]UsageCounts, error) {
	var rows []struct {
		DeploymentID uint
		UsageCounts
	}
	err := f.where(r.rows(acrossTenants(s.reader().WithContext(ctx)).db)).
		Select("deployment_id, " + usageSums).Group("deployment_id").Scan(&rows).Error
	out := make(map[uint]UsageCounts, len(rows))
	for _, row := range rows {
		out[row.DeploymentID] = row.UsageCounts
	}
	return out, err
}
