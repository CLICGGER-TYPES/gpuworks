package store

import "gorm.io/gorm"

// addUsageTenants gives usage_hourly and usage_daily their tenant (ADR 0099
// decisions 1 and 3) by rebuilding them from their shapes at this migration
// (usageHourlyV273, usageDailyV273), as migration 265
// does for deployments: tenant_id NOT NULL with its CHECK and no default,
// in the primary key after the hour or the day, and the per-tenant indexes
// (tenant_id, hour_ms) and (tenant_id, day) beside the per-key ones. The
// primary key changes, which SQLite can only do by rebuilding. Every
// existing row is the default tenant's: every key, account and deployment
// is until a second tenant can be created. The tables have no
// AUTOINCREMENT, so there is no record to carry. The roll-up's records
// (usage_rolled_days, usage_rollup_state) are platform data and are not
// rebuilt. The tenancy marker stays at version 1 (ADR 0099 decision 7).
func addUsageTenants(db *gorm.DB) error {
	keep := tenantRebuild{keepIndexes: true}
	if err := rebuildTable(db, "usage_hourly", &usageHourlyV273{}, keep); err != nil {
		return err
	}
	return rebuildTable(db, "usage_daily", &usageDailyV273{}, keep)
}
