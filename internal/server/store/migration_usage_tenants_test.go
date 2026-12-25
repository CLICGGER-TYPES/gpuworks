package store

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestUsageTenants' ./internal/server/store/

// usageRebuild is migration 273: usage_hourly and usage_daily rebuilt with
// tenant_id in their primary keys.
func usageRebuild() ownedRebuild {
	return ownedRebuild{
		name:    "usage_tenants",
		version: 273,
		tables:  []string{"usage_hourly", "usage_daily"},
		seed: func(t *testing.T, db *gorm.DB) {
			if !db.Migrator().HasTable("usage_hourly") {
				return
			}
			execAll(t, db,
				`INSERT INTO usage_hourly (hour_ms, api_key_id, user_id, deployment_id, source, requests, prompt_tokens, completion_tokens) VALUES (1761091200000, 3, 1, 17, 0, 4, 400, 40), (1761091200000, 0, 1, 17, 1, 1, 100, 10), (1761094800000, 3, 1, 18, 0, 2, 200, 20)`,
				`INSERT INTO usage_daily (day, api_key_id, user_id, deployment_id, source, requests, prompt_tokens, cached_tokens) VALUES (20261021, 3, 1, 17, 0, 9, 900, 300), (20261021, 0, 1, 17, 1, 1, 100, 0)`,
				`INSERT INTO usage_rolled_days (day) VALUES (20261021)`)
		},
		rows: []string{
			`SELECT 'h|' || hour_ms || '|' || api_key_id || '|' || user_id || '|' || deployment_id || '|' || source || '|' || requests || '|' || prompt_tokens || '|' || completion_tokens FROM usage_hourly ORDER BY hour_ms, api_key_id, deployment_id, source`,
			`SELECT 'd|' || day || '|' || api_key_id || '|' || user_id || '|' || deployment_id || '|' || source || '|' || requests || '|' || prompt_tokens || '|' || cached_tokens FROM usage_daily ORDER BY day, api_key_id, source`,
			`SELECT 'r|' || day FROM usage_rolled_days ORDER BY day`,
		},
		indexes: map[string]string{
			"usage_hourly":                 "PRIMARY KEY (`hour_ms`,`tenant_id`,`api_key_id`,`user_id`,`deployment_id`,`source`)",
			"usage_daily":                  "PRIMARY KEY (`day`,`tenant_id`,`api_key_id`,`user_id`,`deployment_id`,`source`)",
			"idx_usage_hourly_tenant_hour": "(`tenant_id`,`hour_ms`)",
			"idx_usage_daily_tenant_day":   "(`tenant_id`,`day`)",
			"idx_usage_hourly_key":         "(`api_key_id`,`hour_ms`)",
			"idx_usage_daily_key":          "(`api_key_id`,`day`)",
		},
		// Migration 324 (metering_facts) widens the per-tenant indexes to
		// the order a metering page goes in.
		headIndexes: map[string]string{
			"usage_hourly":                 "PRIMARY KEY (`hour_ms`,`tenant_id`,`api_key_id`,`user_id`,`deployment_id`,`source`)",
			"usage_daily":                  "PRIMARY KEY (`day`,`tenant_id`,`api_key_id`,`user_id`,`deployment_id`,`source`)",
			"idx_usage_hourly_tenant_page": "(`tenant_id`,`hour_ms`,`api_key_id`,`user_id`,`deployment_id`,`source`)",
			"idx_usage_daily_tenant_page":  "(`tenant_id`,`day`,`api_key_id`,`user_id`,`deployment_id`,`source`)",
			"idx_usage_hourly_key":         "(`api_key_id`,`hour_ms`)",
			"idx_usage_daily_key":          "(`api_key_id`,`day`)",
		},
		rewritten: []int{170},
		plans: []ownedPlan{
			{`SELECT * FROM usage_hourly WHERE tenant_id = ? AND hour_ms >= ? AND hour_ms < ? ORDER BY hour_ms`, "idx_usage_hourly_tenant_page", []any{DefaultTenantID, 0, 1}},
			{`SELECT * FROM usage_daily WHERE tenant_id = ? AND day >= ? AND day < ? ORDER BY day`, "idx_usage_daily_tenant_page", []any{DefaultTenantID, 0, 1}},
		},
		apply: addUsageTenants,
	}
}

// Migration 273 puts every usage row in the default tenant, copies every
// row, leaves the roll-up's records alone and builds the tables the
// entities describe, with tenant_id in the primary key, from every schema a
// database may come from.
func TestUsageTenantsMigration(t *testing.T) {
	testRebuild(t, usageRebuild())
}

// Neither usage table has AUTOINCREMENT, before or after the rebuild:
// there is no high-water mark to carry.
func TestUsageTenantsMigrationLeavesNoSequence(t *testing.T) {
	st := newTestStore(t)
	var ddl []string
	if err := st.DB().Raw(`SELECT sql FROM sqlite_schema WHERE type = 'table' AND name IN ('usage_hourly', 'usage_daily')`).Scan(&ddl).Error; err != nil || len(ddl) != 2 {
		t.Fatalf("tables = %v (%v)", ddl, err)
	}
	for _, sql := range ddl {
		if strings.Contains(strings.ToUpper(sql), "AUTOINCREMENT") {
			t.Fatalf("a usage table has AUTOINCREMENT:\n%s", sql)
		}
	}
}
