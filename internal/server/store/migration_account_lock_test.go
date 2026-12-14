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
	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/version"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// accountStatesMarkers returns the account_states rows of plugin_markers.
func accountStatesMarkers(t *testing.T, db *gorm.DB) []PluginMarker {
	t.Helper()
	var rows []PluginMarker
	if err := db.Where("name = ?", AccountStatesMarker).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// accountDatabaseAt260 is a file database migrated through 260, the shape a
// release before the lock leaves, holding an administrator, a disabled
// member and a link, all in the default tenant.
func accountDatabaseAt260(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	var through []migration
	for _, m := range migrations {
		if m.Version <= 260 {
			through = append(through, m)
		}
	}
	if err := migrateDB(db, through); err != nil {
		t.Fatalf("migrating to 260: %v", err)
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
	closeGorm(t, db)
	return path
}

// accountLockDB is accountDatabaseAt260, open.
func accountLockDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(accountDatabaseAt260(t)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeGorm(t, db) })
	return db
}

// The migration adds the three lock columns, empty on every row and with
// the table's constraints, and the account_states marker written by this
// build; running it again changes nothing and leaves one marker.
func TestAccountLockMigrationAddsTheLockAndItsMarker(t *testing.T) {
	db := accountLockDB(t)
	m := migrationByName(t, "account_lock")
	if m.Version != 261 || LatestMigration() < m.Version {
		t.Fatalf("account_lock is migration %d, want 261 at or before the head (%d)", m.Version, LatestMigration())
	}
	before := accountRows(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if after := accountRows(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed by the migration:\nbefore %v\nafter  %v", before, after)
	}
	var locked int64
	if err := db.Raw(`SELECT COUNT(*) FROM users WHERE locked_at IS NOT NULL OR locked_until IS NOT NULL OR lock_reason IS NOT NULL`).Scan(&locked).Error; err != nil || locked != 0 {
		t.Fatalf("%d rows carry a lock after the migration (%v)", locked, err)
	}
	assertAccountLockColumns(t, accountSchema(t, db)["users"])
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != AccountStatesLockVersion || got[0].WrittenBy != version.Version || got[0].UpdatedAt.IsZero() {
		t.Fatalf("account_states marker = %+v, want version 1 written by %s", got, version.Version)
	}
	assertLockConstraints(t, db)

	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("migration records=%d err=%v", markers, err)
	}
	if got := accountStatesMarkers(t, db); len(got) != 1 {
		t.Fatalf("account_states markers after a second run = %+v, want one", got)
	}
}

// Applying the step itself twice, as a second process racing the first start
// would, finds the columns and the marker in place and changes nothing.
func TestAccountLockMigrationStepIsIdempotent(t *testing.T) {
	db := accountLockDB(t)
	for i := 0; i < 2; i++ {
		if err := db.Transaction(addAccountLock); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	assertAccountLockColumns(t, accountSchema(t, db)["users"])
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != 1 {
		t.Fatalf("account_states markers after two runs = %+v, want one at version 1", got)
	}
}

// The step never lowers an account_states marker a later step raised, and
// keeps the build that raised it named.
func TestAccountLockMigrationKeepsAHigherMarker(t *testing.T) {
	db := accountLockDB(t)
	if err := db.Create(&PluginMarker{Name: AccountStatesMarker, Version: 2, WrittenBy: "v27.6.0", UpdatedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(addAccountLock); err != nil {
		t.Fatal(err)
	}
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != 2 || got[0].WrittenBy != "v27.6.0" {
		t.Fatalf("account_states marker = %+v, want version 2 by v27.6.0 kept", got)
	}
}

// A failure after the columns were added rolls back the columns, the
// migration record and the marker together: the next start repeats the
// whole step.
func TestAccountLockMigrationRollsBackItsStepRecordAndMarker(t *testing.T) {
	db := accountLockDB(t)
	m := migrationByName(t, "account_lock")
	rows, schema := accountRows(t, db), accountSchema(t, db)
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		if !tx.Migrator().HasColumn("users", "lock_reason") || len(accountStatesMarkers(t, tx)) != 1 {
			return fmt.Errorf("the step did not run before the injected failure")
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	for _, c := range accountLockColumns {
		if db.Migrator().HasColumn("users", c.name) {
			t.Fatalf("users.%s survived the rollback", c.name)
		}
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
	if got := accountStatesMarkers(t, db); len(got) != 0 {
		t.Fatalf("account_states marker survived the rollback: %+v", got)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	assertAccountLockColumns(t, accountSchema(t, db)["users"])
	if got := accountStatesMarkers(t, db); len(got) != 1 || got[0].Version != 1 {
		t.Fatalf("account_states marker after the retry = %+v, want version 1", got)
	}
}

// The marker the store writes is the one this build reads, at the same
// version, and a database with it starts; one at the next version, or a
// build that does not know the marker, refuses to start (ADR 0100 decision 9).
func TestTheAccountStatesMarkerIsOneThisBuildReads(t *testing.T) {
	if got, ok := compat.CoreMarkers()[AccountStatesMarker]; !ok || got != AccountStatesMarkerVersion {
		t.Fatalf("compat reads %s at %d (listed %v), the store writes %d", AccountStatesMarker, got, ok, AccountStatesMarkerVersion)
	}
	stored := []extapi.Marker{{Name: AccountStatesMarker, Version: AccountStatesMarkerVersion, WrittenBy: "v26.12.1"}}
	if err := compat.CheckStartup(stored); err != nil {
		t.Fatalf("this build refuses its own account_states marker: %v", err)
	}
	newer := []extapi.Marker{{Name: AccountStatesMarker, Version: AccountStatesMarkerVersion + 1, WrittenBy: "v27.6.0"}}
	if err := compat.CheckStartup(newer); extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("account_states marker at the next version = %v, want %s", err, extapi.ErrorStateTooNew)
	}
	known := compat.CoreMarkers()
	delete(known, AccountStatesMarker)
	if err := extapi.CheckMarkers(stored, known); extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("a build that does not know the account_states marker = %v, want %s", err, extapi.ErrorStateTooNew)
	}
}

// A database upgraded from a release that ran migration 257 and a new
// database leave migration 261 with exactly the same users table: 257
// builds users from its frozen shape on both (usersV257), so the lock
// columns come from 261 everywhere.
func TestUpgradedAndNewDatabasesHaveTheSameLockColumns(t *testing.T) {
	upgraded, err := Open(accountDatabaseAt260(t), bus.New())
	if err != nil {
		t.Fatalf("upgrading a schema-260 database: %v", err)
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
	assertAccountLockColumns(t, want["users"])
	assertAccountTables(t, want)
	assertLockConstraints(t, fresh.DB())
}

// releasedUsersV257 is the users table a released build that ran migration
// 257 left (read from a database the build before migration 261 created),
// the shape usersV257 must keep reproducing.
var releasedUsersV257 = map[string]string{
	"idx_users_tenant":          "CREATE INDEX `idx_users_tenant` ON `users`(`tenant_id`)",
	"idx_users_tenant_username": "CREATE UNIQUE INDEX `idx_users_tenant_username` ON `users`(`tenant_id`,`username`)",
	"users": "CREATE TABLE `users` (`id` integer PRIMARY KEY AUTOINCREMENT,`tenant_id` integer NOT NULL,`username` text,`password_hash` text,`role` text," +
		"`local_admin` numeric NOT NULL DEFAULT false,`disabled_at` datetime,`created_at` datetime,`updated_at` datetime," +
		"CONSTRAINT `chk_users_local_admin_tenant` CHECK (local_admin = 0 OR tenant_id = 1),CONSTRAINT `chk_users_tenant_id` CHECK (tenant_id > 0))",
}

// Migration 257 builds users from its frozen shape exactly as the released
// build built it from the entity: a database that ran 257 under a release
// and one that runs it now reach 261 with the same table.
func TestTheFrozen257UsersShapeIsTheReleasedTable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(accountDatabaseAt260(t)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeGorm(t, db) })
	got := map[string]string{}
	for name, ddl := range accountSchema(t, db) {
		if name == "users" || strings.HasPrefix(name, "idx_users_") {
			got[name] = ddl
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(releasedUsersV257) {
		t.Fatalf("users after 257\n  %v\nreleased\n  %v", got, releasedUsersV257)
	}
}

// assertAccountLockColumns checks the users DDL carries the three columns
// with their constraints, as migration 261 adds them.
func assertAccountLockColumns(t *testing.T, ddl string) {
	t.Helper()
	for _, c := range accountLockColumns {
		if !strings.Contains(ddl, c.definition) {
			t.Fatalf("users has no %s:\n%s", c.definition, ddl)
		}
	}
}

// assertLockConstraints writes lock rows through GORM, the way the store
// writes them, and checks the database takes a whole lock and refuses every
// partial or inconsistent one. Times are the store's UTC times, so the
// comparison of locked_until with locked_at is the one the store relies on.
func assertLockConstraints(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Now().UTC()
	later, earlier := now.Add(time.Hour), now.Add(-time.Hour)
	str := func(s string) *string { return &s }
	write := func(name string, at, until *time.Time, reason *string) error {
		return db.Exec(`INSERT INTO users (tenant_id, username, role, locked_at, locked_until, lock_reason, created_at, updated_at) VALUES (1, ?, 'user', ?, ?, ?, ?, ?)`,
			name, at, until, reason, now, now).Error
	}
	for _, ok := range []struct {
		name      string
		at, until *time.Time
		reason    *string
	}{
		{"lock-admin", &now, nil, str("admin")},
		{"lock-policy-until", &now, &later, str("policy")},
		{"lock-security", &now, nil, str("security")},
		// A lock that already expired is still a whole lock: expiry is
		// judged on read, never written.
		{"lock-expired", &earlier, &now, str("admin")},
	} {
		if err := write(ok.name, ok.at, ok.until, ok.reason); err != nil {
			t.Fatalf("%s refused: %v", ok.name, err)
		}
	}
	for _, bad := range []struct {
		name      string
		at, until *time.Time
		reason    *string
	}{
		{"reason-without-lock", nil, nil, str("admin")},
		{"lock-without-reason", &now, nil, nil},
		{"until-without-lock", nil, &later, nil},
		{"until-before-lock", &now, &earlier, str("admin")},
		{"until-at-lock", &now, &now, str("admin")},
		{"reason-outside-the-set", &now, nil, str("vacation")},
	} {
		err := write(bad.name, bad.at, bad.until, bad.reason)
		if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Fatalf("%s = %v, want the CHECK refusal", bad.name, err)
		}
	}
}
