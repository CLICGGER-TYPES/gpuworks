package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// displayNameDB is a file database migrated through every migration before
// user_display_name, holding an administrator, a disabled member and a link.
func displayNameDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db := openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	m := migrationByName(t, "user_display_name")
	var before []migration
	for _, each := range migrations {
		if each.Version < m.Version {
			before = append(before, each)
		}
	}
	if err := migrateDB(db, before); err != nil {
		t.Fatalf("migrating to the version before %d: %v", m.Version, err)
	}
	for _, stmt := range []string{
		`INSERT INTO users (id, tenant_id, username, role, local_admin, created_at, updated_at) VALUES (7, 1, 'admin', 'admin', 1, '2026-01-02 03:04:05', '2026-01-03 03:04:05')`,
		`INSERT INTO users (id, tenant_id, username, role, disabled_at, created_at, updated_at) VALUES (8, 1, 'carol', 'user', '2026-02-02 03:04:05', '2026-02-01 03:04:05', '2026-02-02 03:04:05')`,
		`INSERT INTO user_identities (tenant_id, user_id, source, subject, created_at) VALUES (1, 8, 'acme', 'corp:9', '2026-02-01 03:04:05')`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return db, path
}

func displayNames(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var rows []string
	if err := db.Raw(`SELECT id || '=' || display_name FROM users ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return strings.Join(rows, ",")
}

// Migration 295 adds users.display_name, empty on every existing row and
// with the length CHECK, changes no other row or column, and running it
// again changes nothing (ADR 0135 decision 1).
//
//	go test -tags tenantguard ./internal/server/store -run 'TestUserDisplayNameMigration|TestUpgradedAndNewDatabasesHaveTheSameDisplayName'
func TestUserDisplayNameMigrationAddsTheColumn(t *testing.T) {
	db, _ := displayNameDB(t)
	m := migrationByName(t, "user_display_name")
	if m.Version != 295 || LatestMigration(false) < m.Version {
		t.Fatalf("user_display_name is migration %d, want 295 at or before the head (%d)", m.Version, LatestMigration(false))
	}
	rows := accountRows(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if got := accountRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows changed by the migration:\nbefore %v\nafter  %v", rows, got)
	}
	if got := displayNames(t, db); got != "7=,8=" {
		t.Fatalf("display names after the migration = %q, want all empty", got)
	}
	if ddl := accountSchema(t, db)["users"]; !strings.Contains(ddl, userDisplayNameColumn) {
		t.Fatalf("users has no %s:\n%s", userDisplayNameColumn, ddl)
	}
	if err := db.Exec(`UPDATE users SET display_name = ? WHERE id = 8`, strings.Repeat("名", 129)).Error; err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("129 characters = %v, want the CHECK refusal", err)
	}
	if err := db.Exec(`INSERT INTO users (tenant_id, username, role, created_at, updated_at) VALUES (1, 'dave', 'user', '2026-03-01 00:00:00', '2026-03-01 00:00:00')`).Error; err != nil {
		t.Fatalf("an insert without a display name: %v", err)
	}
	if got := displayNames(t, db); !strings.HasSuffix(got, "=") {
		t.Fatalf("a row inserted without a display name = %q, want empty", got)
	}

	schema := accountSchema(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(addUserDisplayName); err != nil {
		t.Fatalf("the step itself again: %v", err)
	}
	if got := accountSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("schema after a second run\n  %v\nwant\n  %v", got, schema)
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&records).Error; err != nil || records != 1 {
		t.Fatalf("migration records=%d err=%v, want 1", records, err)
	}
}

// A failure after the column was added rolls back the column and the
// migration record together, and the next start repeats the step.
func TestUserDisplayNameMigrationRollsBackItsStepAndRecord(t *testing.T) {
	db, _ := displayNameDB(t)
	m := migrationByName(t, "user_display_name")
	rows, schema := accountRows(t, db), accountSchema(t, db)
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		if !tx.Migrator().HasColumn("users", "display_name") {
			return fmt.Errorf("the step did not run before the injected failure")
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	if db.Migrator().HasColumn("users", "display_name") {
		t.Fatal("users.display_name survived the rollback")
	}
	if got := accountSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("account tables after the rollback\n  %v\nwant\n  %v", got, schema)
	}
	if got := accountRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the rollback = %v, want %v", got, rows)
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&records).Error; err != nil || records != 0 {
		t.Fatalf("migration records=%d err=%v, want 0", records, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	if got := displayNames(t, db); got != "7=,8=" {
		t.Fatalf("display names after the retry = %q", got)
	}
}

// A database upgraded through 295 and a new one have the same users table,
// and an account created through the entity reads its display name back.
func TestUpgradedAndNewDatabasesHaveTheSameDisplayName(t *testing.T) {
	_, path := displayNameDB(t)
	upgraded, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	got, want := accountSchema(t, upgraded.DB()), accountSchema(t, fresh.DB())
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("upgraded account schema\n  %v\nnew account schema\n  %v", got, want)
	}
	assertAccountTables(t, want)
	if !strings.Contains(want["users"], userDisplayNameColumn) {
		t.Fatalf("users has no display name:\n%s", want["users"])
	}
	u, _, err := fresh.InTenant(DefaultTenantID).CreateNamedExternalUser("erin", "Erin", "acme", "corp:1")
	if err != nil {
		t.Fatal(err)
	}
	if back, err := fresh.UserByID(u.ID); err != nil || back.DisplayName != "Erin" {
		t.Fatalf("read back = %+v, %v", back, err)
	}
}
