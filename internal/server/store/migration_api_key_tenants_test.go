package store

import (
	"path/filepath"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestAPIKeyTenants' ./internal/server/store/

// apiKeyRebuild is migration 270: api_keys rebuilt with tenant_id.
func apiKeyRebuild() ownedRebuild {
	return ownedRebuild{
		name:    "api_key_tenants",
		version: 270,
		tables:  []string{"api_keys"},
		// Keys 3 and 4, with 5 given out and deleted so the sequence is
		// ahead of the highest id left (a copy alone would set it to 4);
		// key 4 is the default key, without an owner.
		seed: func(t *testing.T, db *gorm.DB) {
			if !db.Migrator().HasTable("api_keys") {
				return
			}
			execAll(t, db,
				`INSERT INTO api_keys (id, name, prefix, hash, user_id) VALUES (3, 'ci', 'gw_aaaa', 'h3', 1), (4, 'default', 'gw_cccc', 'h4', 0), (5, 'gone', 'gw_bbbb', 'h5', 1)`,
				`DELETE FROM api_keys WHERE id = 5`)
		},
		rows:      []string{`SELECT 'k|' || id || '|' || name || '|' || prefix || '|' || hash || '|' || user_id FROM api_keys ORDER BY id`},
		sequences: map[string]int64{"api_keys": 5},
		indexes: map[string]string{
			"idx_api_keys_tenant":      "(`tenant_id`)",
			"idx_api_keys_tenant_user": "(`tenant_id`,`user_id`)",
			"idx_api_keys_prefix":      "(`prefix`)",
			"idx_api_keys_user_id":     "(`user_id`)",
		},
		rewritten: []int{1},
		legacy:    legacyV1APIKeyDatabase,
		plans: []ownedPlan{
			{`SELECT * FROM api_keys WHERE tenant_id = ? ORDER BY id desc`, "idx_api_keys_tenant", []any{DefaultTenantID}},
			{`SELECT * FROM api_keys WHERE tenant_id = ? AND user_id = ? ORDER BY id desc`, "idx_api_keys_tenant_user", []any{DefaultTenantID, 1}},
			{`SELECT count(*) FROM api_keys WHERE tenant_id = ? AND user_id = ? AND revoked_at IS NULL`, "idx_api_keys_tenant_user", []any{DefaultTenantID, 1}},
			{`SELECT * FROM api_keys WHERE tenant_id = ? AND prefix = ? LIMIT 1`, "idx_api_keys_prefix", []any{DefaultTenantID, "gw_aaaa"}},
		},
		apply: addAPIKeyTenants,
	}
}

// legacyV1APIKeyDatabase is a database from before schema versions with the
// first api_keys, which the baseline adopts.
func legacyV1APIKeyDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db := openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	execAll(t, db,
		"CREATE TABLE `api_keys` (`id` integer PRIMARY KEY AUTOINCREMENT,`name` text,`prefix` text,`hash` text,`user_id` integer,`created_at` datetime,`last_used` datetime)",
		"CREATE UNIQUE INDEX `idx_api_keys_prefix` ON `api_keys`(`prefix`)")
	apiKeyRebuild().seed(t, db)
	closeGorm(t, db)
	return path
}

// Migration 270 puts every API key in the default tenant, copies every row,
// keeps the AUTOINCREMENT record and builds the table the entity describes,
// from every schema a database may come from.
func TestAPIKeyTenantsMigration(t *testing.T) {
	testRebuild(t, apiKeyRebuild())
}
