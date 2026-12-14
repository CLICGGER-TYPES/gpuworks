package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/version"
)

// tenantDatabaseAt317 is a file database migrated through 317, the shape a
// release before the tenant state leaves, holding the default tenant and a
// second one, with the account_states marker at its lock version.
func tenantDatabaseAt317(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeGorm(t, db) })
	var through []migration
	for _, m := range migrations {
		if m.Version <= 317 {
			through = append(through, m)
		}
	}
	if err := migrateDB(db, through); err != nil {
		t.Fatalf("migrating to 317: %v", err)
	}
	if err := db.Exec(`INSERT INTO tenants (id, slug, name, created_at) VALUES (2, 'acme', 'Acme', '2026-12-01 03:04:05')`).Error; err != nil {
		t.Fatal(err)
	}
	return db
}

// tenantSchema is the DDL of the tenants table and its indexes, by name.
func tenantSchema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct{ Name, SQL string }
	if err := db.Raw(`SELECT name, sql FROM sqlite_schema WHERE tbl_name = 'tenants' AND sql IS NOT NULL ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

// tenantRowsText is every tenant row as text, for comparing before and
// after a migration.
func tenantRowsText(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []string
	if err := db.Raw(`SELECT id || '|' || slug || '|' || name || '|' || created_at FROM tenants ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func assertTenantStateColumns(t *testing.T, ddl string) {
	t.Helper()
	for _, c := range tenantStateColumns {
		if !strings.Contains(ddl, c.definition) {
			t.Fatalf("tenants lacks %s:\n%s", c.definition, ddl)
		}
	}
}

// assertTenantStateConstraints writes each shape the constraints allow and
// refuse: the default tenant is never disabled, a disable has its reason and
// a reason its disable, and the reason is one of the closed set.
func assertTenantStateConstraints(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Now().UTC()
	write := func(id int, at *time.Time, reason any) error {
		return db.Exec(`UPDATE tenants SET disabled_at = ?, disable_reason = ? WHERE id = ?`, at, reason, id).Error
	}
	for _, reason := range []string{LockReasonAdmin, LockReasonPolicy, LockReasonSecurity} {
		if err := write(2, &now, reason); err != nil {
			t.Fatalf("disable tenant 2 for %s: %v", reason, err)
		}
	}
	if err := write(2, nil, nil); err != nil {
		t.Fatalf("enable tenant 2: %v", err)
	}
	for _, bad := range []struct {
		name   string
		id     int
		at     *time.Time
		reason any
	}{
		{"the default tenant disabled", 1, &now, LockReasonAdmin},
		{"a disable without a reason", 2, &now, nil},
		{"a reason without a disable", 2, nil, LockReasonAdmin},
		{"a reason outside the set", 2, &now, "billing"},
	} {
		if err := write(bad.id, bad.at, bad.reason); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("%s was written (%v)", bad.name, err)
		}
	}
	if err := write(2, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// Migration 318 adds the two state columns, empty on every row, with their
// constraints, and raises the account_states marker to its tenant version
// in the same step; running it again changes nothing.
func TestTenantStateMigrationAddsTheStateAndRaisesTheMarker(t *testing.T) {
	db := tenantDatabaseAt317(t)
	m := migrationByName(t, "tenant_state")
	if m.Version != 318 || LatestMigration() < m.Version {
		t.Fatalf("tenant_state is migration %d, want 318 at or before the head (%d)", m.Version, LatestMigration())
	}
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != AccountStatesLockVersion {
		t.Fatalf("account_states marker at 317 = %+v, want version %d", got, AccountStatesLockVersion)
	}
	before := tenantRowsText(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if after := tenantRowsText(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed by the migration:\nbefore %v\nafter  %v", before, after)
	}
	var disabled int64
	if err := db.Raw(`SELECT COUNT(*) FROM tenants WHERE disabled_at IS NOT NULL OR disable_reason IS NOT NULL`).Scan(&disabled).Error; err != nil || disabled != 0 {
		t.Fatalf("%d tenants are disabled after the migration (%v)", disabled, err)
	}
	assertTenantStateColumns(t, tenantSchema(t, db)["tenants"])
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != AccountStatesTenantVersion || got[0].WrittenBy != version.Version {
		t.Fatalf("account_states marker = %+v, want version %d by %s", got, AccountStatesTenantVersion, version.Version)
	}
	assertTenantStateConstraints(t, db)

	schema := tenantSchema(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(addTenantState); err != nil {
		t.Fatalf("the step run again: %v", err)
	}
	if got := tenantSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("schema after a second run\n  %v\nwant\n  %v", got, schema)
	}
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != AccountStatesTenantVersion {
		t.Fatalf("account_states markers after a second run = %+v", got)
	}
}

// A failure after the columns were added rolls back the columns, the
// migration record and the raised marker together: the next start repeats
// the whole step.
func TestTenantStateMigrationRollsBackItsStepRecordAndMarker(t *testing.T) {
	db := tenantDatabaseAt317(t)
	m := migrationByName(t, "tenant_state")
	rows, schema := tenantRowsText(t, db), tenantSchema(t, db)
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		if got := accountStatesMarkers(t, tx); !tx.Migrator().HasColumn("tenants", "disable_reason") || len(got) != 1 || got[0].Version != AccountStatesTenantVersion {
			return fmt.Errorf("the step did not run before the injected failure")
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	if got := tenantSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("tenants after the rollback\n  %v\nwant\n  %v", got, schema)
	}
	if got := tenantRowsText(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the rollback = %v, want %v", got, rows)
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&records).Error; err != nil || records != 0 {
		t.Fatalf("migration records=%d err=%v, want 0", records, err)
	}
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != AccountStatesLockVersion {
		t.Fatalf("account_states marker after the rollback = %+v, want version %d", got, AccountStatesLockVersion)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	assertTenantStateColumns(t, tenantSchema(t, db)["tenants"])
}

// releasedTenantsV257 is the tenants table a released build that ran
// migration 257 left, the shape tenantV257 must keep reproducing.
var releasedTenantsV257 = map[string]string{
	"idx_tenants_slug": "CREATE UNIQUE INDEX `idx_tenants_slug` ON `tenants`(`slug`)",
	"tenants":          "CREATE TABLE `tenants` (`id` integer PRIMARY KEY AUTOINCREMENT,`slug` text NOT NULL,`name` text NOT NULL,`created_at` datetime)",
}

// Migration 257 builds tenants from its frozen shape exactly as the
// released build built it from the entity, and a database upgraded from it
// and a new one reach the head with the same tenants table: the state
// columns and their constraints come from 318 everywhere.
func TestUpgradedAndNewDatabasesHaveTheSameTenantsTable(t *testing.T) {
	at317 := tenantDatabaseAt317(t)
	got := tenantSchema(t, at317)
	if fmt.Sprint(got) != fmt.Sprint(releasedTenantsV257) {
		t.Fatalf("tenants after 257\n  %v\nreleased\n  %v", got, releasedTenantsV257)
	}
	path := filepath.Join(t.TempDir(), "upgraded.db")
	old, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	var through []migration
	for _, m := range migrations {
		if m.Version <= 317 {
			through = append(through, m)
		}
	}
	if err := migrateDB(old, through); err != nil {
		t.Fatal(err)
	}
	closeGorm(t, old)
	upgraded, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading a schema-317 database: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	up, nw := tenantSchema(t, upgraded.DB()), tenantSchema(t, fresh.DB())
	if fmt.Sprint(up) != fmt.Sprint(nw) {
		t.Fatalf("upgraded tenants\n  %v\nnew tenants\n  %v", up, nw)
	}
	assertTenantStateColumns(t, nw["tenants"])
}
