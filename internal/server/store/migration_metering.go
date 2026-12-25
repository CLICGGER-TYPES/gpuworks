package store

import (
	"time"

	"gorm.io/gorm"
)

// MeteringMarker is the core version marker of the metering facts (ADR 0103
// decision 7). Migration 324 writes it at MeteringMarkerVersion in the
// transaction that creates the metering tables, so a release from v26.12.0
// on that does not know it refuses to start (PLUGIN_STATE_TOO_NEW) instead
// of adding tokens to hours that are already closed, sampling no card time
// and moving no writer's watermark. It is never deleted or lowered.
// compat.CoreMarkers lists it, and a test keeps the two equal.
const (
	MeteringMarker        = "metering"
	MeteringMarkerVersion = 1
)

// Index names migration 324 replaces and adds: the per-tenant usage
// indexes widened to the order a metering page goes in (ADR 0103
// decision 1).
const (
	legacyUsageHourlyTenantIndex = "idx_usage_hourly_tenant_hour"
	legacyUsageDailyTenantIndex  = "idx_usage_daily_tenant_day"
	usageHourlyTenantPageIndex   = "idx_usage_hourly_tenant_page"
	usageDailyTenantPageIndex    = "idx_usage_daily_tenant_page"
)

// addMeteringFacts is migration 324 at the time it runs.
func addMeteringFacts(db *gorm.DB) error {
	return addMeteringFactsAt(db, time.Now().UTC())
}

// meteringAnchorMS is where metering begins for a migration that runs at
// now: the first whole UTC hour after it.
func meteringAnchorMS(now time.Time) int64 {
	return now.UTC().Truncate(time.Hour).Add(time.Hour).UnixMilli()
}

// restampMeteringAnchor moves the anchor of a database just replayed from the
// migrated-schema record (migrateInMemory) to the hour the migration would
// pick now. The record is made once per process; replayed after an hour
// boundary, its anchor would lie in the past, unlike any real migration's.
// A freshly migrated database holds the anchor as its only period.
func restampMeteringAnchor(tx *gorm.DB, now time.Time) error {
	return tx.Exec(`UPDATE metering_periods SET hour_ms = ?`, meteringAnchorMS(now)).Error
}

// addMeteringFactsAt creates the metering tables (ADR 0103 decisions 1, 2
// and 7) in one transaction with the metering marker:
//
//   - card_time_hourly and card_time_daily, tenant data with tenant_id in
//     their primary keys from the start;
//   - metering_periods, with the anchor: an open row for the first whole
//     hour after now. Metering begins there; the hour the migration runs in
//     holds part of an hour's card time and is no period. A database that
//     already has a period keeps it (a second run adds none);
//   - metering_writers, empty: each process adds its own row when it starts;
//   - usage_rolled_days.card_samples and partial_samples, nil on every day
//     rolled up before;
//   - the per-tenant usage indexes widened to the page order, so a tenant's
//     page is read in index order without a sort.
//
// Every step finds what an earlier run made and leaves it alone.
func addMeteringFactsAt(db *gorm.DB, now time.Time) error {
	if err := db.AutoMigrate(&CardTimeHourly{}, &CardTimeDaily{}, &MeteringPeriod{}, &MeteringWriter{}); err != nil {
		return err
	}
	anchor := meteringAnchorMS(now)
	if err := db.Exec(`INSERT INTO metering_periods (hour_ms, card_samples) SELECT ?, 0 WHERE NOT EXISTS (SELECT 1 FROM metering_periods)`, anchor).Error; err != nil {
		return err
	}
	m := db.Migrator()
	for _, column := range []string{"card_samples", "partial_samples"} {
		if m.HasTable("usage_rolled_days") && !m.HasColumn("usage_rolled_days", column) {
			if err := db.Exec("ALTER TABLE `usage_rolled_days` ADD COLUMN `" + column + "` integer").Error; err != nil {
				return err
			}
		}
	}
	for _, step := range []struct {
		model    any
		table    string
		old, new string
	}{
		{&UsageHourly{}, "usage_hourly", legacyUsageHourlyTenantIndex, usageHourlyTenantPageIndex},
		{&UsageDaily{}, "usage_daily", legacyUsageDailyTenantIndex, usageDailyTenantPageIndex},
	} {
		if !m.HasTable(step.table) {
			continue
		}
		if !m.HasIndex(step.model, step.new) {
			if err := m.CreateIndex(step.model, step.new); err != nil {
				return err
			}
		}
		if err := db.Exec("DROP INDEX IF EXISTS `" + step.old + "`").Error; err != nil {
			return err
		}
	}
	return writeCoreMarker(db, MeteringMarker, MeteringMarkerVersion)
}
