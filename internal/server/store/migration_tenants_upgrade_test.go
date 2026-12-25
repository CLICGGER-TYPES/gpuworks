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

// accountDatabaseAt is a file database migrated through every migration up
// to and including last, holding an administrator and, once user_identities
// exists, one link. It is the database a release at that schema leaves.
func accountDatabaseAt(t *testing.T, last int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db := openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	var through []migration
	for _, m := range migrations {
		if m.Version <= last {
			through = append(through, m)
		}
	}
	if err := migrateDB(db, through); err != nil {
		t.Fatalf("migrating to %d: %v", last, err)
	}
	if err := db.Exec(`INSERT INTO users (id, username, role, created_at, updated_at) VALUES (7, 'admin', 'admin', datetime('now'), datetime('now'))`).Error; err != nil {
		t.Fatal(err)
	}
	if db.Migrator().HasTable("user_identities") {
		if err := db.Exec(`INSERT INTO user_identities (user_id, source, subject, created_at) VALUES (7, 'acme', 'corp:9', datetime('now'))`).Error; err != nil {
			t.Fatal(err)
		}
	}
	closeGorm(t, db)
	return path
}

// legacyV1AccountDatabase is a database from before schema versions: a users
// table and no schema_migrations, which the baseline migration adopts.
func legacyV1AccountDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db := openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	for _, stmt := range []string{
		"CREATE TABLE `users` (`id` integer PRIMARY KEY AUTOINCREMENT,`username` text,`password_hash` text,`role` text,`created_at` datetime,`updated_at` datetime)",
		"CREATE UNIQUE INDEX `idx_users_username` ON `users`(`username`)",
		`INSERT INTO users (id, username, role, created_at, updated_at) VALUES (7, 'admin', 'admin', datetime('now'), datetime('now'))`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	closeGorm(t, db)
	return path
}

func closeGorm(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
}

// Whatever schema a database comes from (a legacy v1 database, or one left
// at migration 251, 252, 253, 255 or 256), it leaves the upgrade with exactly the
// account tables of a new database (ADR 0094 decision 6): tenant_id NOT
// NULL with its CHECK and no default, only the tenant keys, and its rows in
// the default tenant. The migrations
// before 257 create the account tables in their frozen pre-tenant shapes
// (migration_account_shapes.go); with the live entities, the one that first
// touched an existing table would try to add tenant_id NOT NULL without a
// default, which SQLite refuses.
func TestEveryUpgradePathEndsWithTheNewAccountSchema(t *testing.T) {
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	want := accountSchema(t, fresh.DB())
	assertAccountTables(t, want)

	for name, path := range map[string]func(*testing.T) string{
		"legacy v1": legacyV1AccountDatabase,
		"at 251":    func(t *testing.T) string { return accountDatabaseAt(t, 251) },
		"at 252":    func(t *testing.T) string { return accountDatabaseAt(t, 252) },
		"at 253":    func(t *testing.T) string { return accountDatabaseAt(t, 253) },
		"at 255":    func(t *testing.T) string { return accountDatabaseAt(t, 255) },
		"at 256":    func(t *testing.T) string { return accountDatabaseAt(t, 256) },
	} {
		t.Run(name, func(t *testing.T) {
			st, err := Open(path(t), bus.New())
			if err != nil {
				t.Fatalf("upgrading: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if got := accountSchema(t, st.DB()); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("upgraded account schema\n  %v\nnew account schema\n  %v", got, want)
			}
			var tenants []TenantID
			if err := st.DB().Raw(`SELECT tenant_id FROM users UNION ALL SELECT tenant_id FROM user_identities`).Scan(&tenants).Error; err != nil {
				t.Fatal(err)
			}
			for _, tenant := range tenants {
				if tenant != DefaultTenantID {
					t.Fatalf("an upgraded row is in tenant %d, want the default tenant", tenant)
				}
			}
			err = st.DB().Exec(`INSERT INTO users (tenant_id, username, role) VALUES (0, 'nobody', 'user')`).Error
			if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
				t.Fatalf("a user in tenant 0 = %v, want the CHECK refusal", err)
			}
			assertTenantIsRequired(t, st.DB())
		})
	}
}

// assertTenantIsRequired checks that every way of writing an account that
// leaves the tenant out is refused: a raw INSERT without the column, a GORM
// Create that omits it, and a Create from a map without it all write NULL,
// which NOT NULL refuses; a zero TenantID writes 0, which the CHECK refuses.
// With a DEFAULT on the column the first three would land in a tenant.
func assertTenantIsRequired(t *testing.T, db *gorm.DB) {
	t.Helper()
	for what, err := range map[string]error{
		"a raw INSERT without tenant_id":   db.Exec(`INSERT INTO users (username, role) VALUES ('raw', 'user')`).Error,
		"a Create that omits tenant_id":    db.Omit("tenant_id").Create(&User{TenantID: DefaultTenantID, Username: "omit", Role: "user"}).Error,
		"a Create from a map":              db.Model(&User{}).Create(map[string]any{"username": "map", "role": "user"}).Error,
		"a raw identity without tenant_id": db.Exec(`INSERT INTO user_identities (user_id, source, subject) VALUES (1, 'acme', 'raw')`).Error,
	} {
		if err == nil || !strings.Contains(err.Error(), "NOT NULL constraint failed") {
			t.Fatalf("%s = %v, want the NOT NULL refusal", what, err)
		}
	}
	err := db.Create(&User{Username: "zero", Role: "user"}).Error
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("a Create with a zero TenantID = %v, want the CHECK refusal", err)
	}
}

// The rebuild keeps AUTOINCREMENT's promise across the upgrade: an id given
// once is never given again, even when its row was deleted. Otherwise the
// next account would take the id of a deleted one, and with it the API keys,
// platform tokens and usage still recorded under it. Account 8 is deleted
// before the upgrade, and so is link 2.
func TestTheUpgradeNeverGivesADeletedAccountsIDAgain(t *testing.T) {
	path := accountDatabaseAt(t, 253)
	db := openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	for _, stmt := range []string{
		`INSERT INTO users (id, username, role) VALUES (8, 'gone', 'user')`,
		`INSERT INTO user_identities (id, user_id, source, subject) VALUES (2, 8, 'acme', 'corp:8')`,
		`DELETE FROM user_identities WHERE id = 2`,
		`DELETE FROM users WHERE id = 8`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	closeGorm(t, db)
	st, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u := &User{TenantID: DefaultTenantID, Username: "next", Role: "user"}
	if err := st.DB().Create(u).Error; err != nil {
		t.Fatal(err)
	}
	if u.ID != 9 {
		t.Fatalf("the first account after the upgrade has id %d, want 9: id 8 belonged to a deleted account", u.ID)
	}
	link := &UserIdentity{UserID: u.ID, TenantID: DefaultTenantID, Source: "acme", Subject: "corp:next"}
	if err := st.DB().Create(link).Error; err != nil {
		t.Fatal(err)
	}
	if link.ID != 3 {
		t.Fatalf("the first link after the upgrade has id %d, want 3: id 2 belonged to a deleted link", link.ID)
	}
	var stale int64
	if err := st.DB().Raw(`SELECT count(*) FROM sqlite_sequence WHERE name LIKE '%_before_tenants'`).Scan(&stale).Error; err != nil || stale != 0 {
		t.Fatalf("sequence records of the renamed tables = %d (%v), want none", stale, err)
	}
}
