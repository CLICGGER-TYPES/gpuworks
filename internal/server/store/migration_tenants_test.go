package store

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/version"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// tenancyMarkers returns the tenancy rows of plugin_markers.
func tenancyMarkers(t *testing.T, db *gorm.DB) []PluginMarker {
	t.Helper()
	var rows []PluginMarker
	if err := db.Where("name = ?", TenancyMarker).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// tenantsDB is a database in the shape before migration 257: users and
// user_identities without tenant_id, with the global unique keys, holding two
// accounts and one link.
func tenantsDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(memdb.DSN(t, "")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	// plugin_markers exists from migration 222 on.
	if err := db.AutoMigrate(&SchemaMigration{}, &PluginMarker{}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, password_hash TEXT, role TEXT, local_admin BOOLEAN NOT NULL DEFAULT 0, disabled_at DATETIME, created_at DATETIME, updated_at DATETIME)`,
		`CREATE UNIQUE INDEX idx_users_username ON users(username)`,
		`CREATE TABLE user_identities (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, source TEXT NOT NULL, subject TEXT NOT NULL, created_at DATETIME, last_sign_in_at DATETIME)`,
		`CREATE INDEX idx_user_identities_user_id ON user_identities(user_id)`,
		`CREATE UNIQUE INDEX idx_user_identities_source_subject ON user_identities(source, subject)`,
		`CREATE INDEX idx_user_identities_source ON user_identities(source)`,
		`INSERT INTO users (id, username, password_hash, role, local_admin, disabled_at, created_at, updated_at) VALUES
			(1, 'admin', 'argon2id$admin', 'admin', 1, NULL, '2026-01-02 03:04:05', '2026-01-03 03:04:05'),
			(2, 'carol', NULL, 'user', 0, '2026-02-02 03:04:05', '2026-02-01 03:04:05', '2026-02-02 03:04:05')`,
		`INSERT INTO user_identities (id, user_id, source, subject, created_at, last_sign_in_at) VALUES (1, 2, 'acme', 'corp:9', '2026-02-01 03:04:05', '2026-02-01 04:04:05')`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return db
}

// accountRows is every row of the account tables, every column but
// tenant_id, in id order.
func accountRows(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT id || '|' || username || '|' || coalesce(password_hash, '') || '|' || role || '|' || local_admin || '|' || coalesce(disabled_at, '') || '|' || coalesce(created_at, '') || '|' || coalesce(updated_at, '') FROM users ORDER BY id`,
		`SELECT id || '|' || user_id || '|' || source || '|' || subject || '|' || coalesce(created_at, '') || '|' || coalesce(last_sign_in_at, '') FROM user_identities ORDER BY id`,
	} {
		var rows []string
		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		out = append(out, rows...)
	}
	return out
}

// indexColumns is the columns of index name in order, empty when it does not
// exist.
func indexColumns(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var cols []struct{ Name string }
	if err := db.Raw(`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, name).Scan(&cols).Error; err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.Name
	}
	return strings.Join(out, ",")
}

func indexUnique(t *testing.T, db *gorm.DB, table, name string) bool {
	t.Helper()
	var rows []struct {
		Name   string
		Unique int
	}
	if err := db.Raw(`SELECT name, "unique" FROM pragma_index_list(?)`, table).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Name == name {
			return r.Unique == 1
		}
	}
	t.Fatalf("%s has no index %s", table, name)
	return false
}

// The migration writes the default tenant, puts every existing account and
// link in it, and turns the global unique keys into keys within a tenant;
// applying it again changes nothing and leaves one marker.
func TestTenantsMigrationPutsAccountsAndIdentitiesInTheDefaultTenant(t *testing.T) {
	db := tenantsDB(t)
	m := migrationByName(t, "tenants")
	if m.Version != 257 || LatestMigration(false) < m.Version {
		t.Fatalf("tenants is migration %d, want 257 at or before the head (%d)", m.Version, LatestMigration(false))
	}
	before := accountRows(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	// The rebuild copies every row and every value; tenant_id is the only
	// new column.
	if after := accountRows(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed by the rebuild:\nbefore %v\nafter  %v", before, after)
	}
	assertAccountTables(t, accountSchema(t, db))
	var tenants []Tenant
	if err := db.Order("id").Find(&tenants).Error; err != nil {
		t.Fatal(err)
	}
	if len(tenants) != 1 || tenants[0].ID != DefaultTenantID || tenants[0].Slug != DefaultTenantSlug || tenants[0].Name != "Default" || tenants[0].CreatedAt.IsZero() {
		t.Fatalf("tenants = %+v, want the default tenant only", tenants)
	}
	// The core marker that keeps older releases off these tables (ADR 0094
	// decision 7.4), written by this build.
	if got := tenancyMarkers(t, db); len(got) != 1 || got[0].Version != 1 || got[0].WrittenBy != version.Version || got[0].UpdatedAt.IsZero() {
		t.Fatalf("tenancy marker = %+v, want version 1 written by %s", got, version.Version)
	}
	for _, table := range []string{"users", "user_identities"} {
		var others int64
		if err := db.Raw(`SELECT COUNT(*) FROM ` + table + ` WHERE tenant_id IS NOT 1`).Scan(&others).Error; err != nil {
			t.Fatal(err)
		}
		if others != 0 {
			t.Fatalf("%d rows of %s are outside the default tenant", others, table)
		}
	}
	for name, want := range map[string]string{
		legacyUsernameIndex:       "",
		legacyIdentityIndex:       "",
		legacyIdentitySourceIndex: "",
		tenantUsernameIndex:       "tenant_id,username",
		tenantUsersIndex:          "tenant_id",
		tenantIdentityIndex:       "tenant_id,source,subject",
		tenantIdentitySourceIndex: "tenant_id,source",
	} {
		if got := indexColumns(t, db, name); got != want {
			t.Fatalf("index %s columns = %q, want %q", name, got, want)
		}
	}
	if !indexUnique(t, db, "users", tenantUsernameIndex) || !indexUnique(t, db, "user_identities", tenantIdentityIndex) {
		t.Fatal("a tenant key is not unique")
	}
	if indexUnique(t, db, "user_identities", tenantIdentitySourceIndex) {
		t.Fatal("the per-source paging index is unique")
	}

	// A username and a (source, subject) pair are unique within a tenant
	// only. Tenant 2 has no row in tenants: nothing creates one yet, and the
	// keys do not depend on it.
	if err := db.Exec(`INSERT INTO users (tenant_id, username, role) VALUES (1, 'carol', 'user')`).Error; err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("a second carol in the default tenant = %v, want the unique key's refusal", err)
	}
	if err := db.Exec(`INSERT INTO users (id, tenant_id, username, role) VALUES (3, 2, 'carol', 'user')`).Error; err != nil {
		t.Fatalf("carol in another tenant: %v", err)
	}
	if err := db.Exec(`INSERT INTO user_identities (tenant_id, user_id, source, subject) VALUES (1, 1, 'acme', 'corp:9')`).Error; err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("a second link of acme corp:9 in the default tenant = %v, want the unique key's refusal", err)
	}
	if err := db.Exec(`INSERT INTO user_identities (user_id, tenant_id, source, subject) VALUES (3, 2, 'acme', 'corp:9')`).Error; err != nil {
		t.Fatalf("acme corp:9 in another tenant: %v", err)
	}

	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	var markers, rows int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("markers=%d err=%v", markers, err)
	}
	if err := db.Model(&Tenant{}).Count(&rows).Error; err != nil || rows != 1 {
		t.Fatalf("tenants after a second run = %d err=%v, want 1", rows, err)
	}
}

// Applying the step itself twice, as a second process racing the first
// start would, finds everything in place and changes nothing.
func TestTenantsMigrationStepIsIdempotent(t *testing.T) {
	db := tenantsDB(t)
	for i := 0; i < 2; i++ {
		if err := db.Transaction(addTenants); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	var rows int64
	if err := db.Model(&Tenant{}).Count(&rows).Error; err != nil || rows != 1 {
		t.Fatalf("tenants = %d err=%v, want 1", rows, err)
	}
	if got := indexColumns(t, db, tenantUsernameIndex); got != "tenant_id,username" {
		t.Fatalf("%s columns = %q", tenantUsernameIndex, got)
	}
	if got := tenancyMarkers(t, db); len(got) != 1 || got[0].Version != 1 {
		t.Fatalf("tenancy markers after two runs = %+v, want one at version 1", got)
	}
}

// The step never lowers a tenancy marker a later step raised.
func TestTenantsMigrationKeepsAHigherTenancyMarker(t *testing.T) {
	db := tenantsDB(t)
	if err := db.Create(&PluginMarker{Name: TenancyMarker, Version: 2, WrittenBy: "v27.6.0"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(addTenants); err != nil {
		t.Fatal(err)
	}
	if got := tenancyMarkers(t, db); len(got) != 1 || got[0].Version != 2 || got[0].WrittenBy != "v27.6.0" {
		t.Fatalf("tenancy marker = %+v, want version 2 by v27.6.0 kept", got)
	}
}

// The marker the store writes is the one this build reads, at the same
// version, and a database with it starts; one at the next version, or a build
// that does not know the marker, refuses to start.
func TestTheTenancyMarkerIsOneThisBuildReads(t *testing.T) {
	if got, ok := compat.CoreMarkers()[TenancyMarker]; !ok || got != TenancyMarkerVersion {
		t.Fatalf("compat reads %s at %d (listed %v), the store writes %d", TenancyMarker, got, ok, TenancyMarkerVersion)
	}
	stored := []extapi.Marker{{Name: TenancyMarker, Version: TenancyMarkerVersion, WrittenBy: "v26.12.1"}}
	if err := compat.CheckStartup(stored, false); err != nil {
		t.Fatalf("this build refuses its own tenancy marker: %v", err)
	}
	newer := []extapi.Marker{{Name: TenancyMarker, Version: TenancyMarkerVersion + 1, WrittenBy: "v27.6.0"}}
	if err := compat.CheckStartup(newer, false); extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("tenancy marker at the next version = %v, want %s", err, extapi.ErrorStateTooNew)
	}
	known := compat.CoreMarkers()
	delete(known, TenancyMarker)
	if err := extapi.CheckMarkers(stored, known); extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("a build that does not know the tenancy marker = %v, want %s", err, extapi.ErrorStateTooNew)
	}
}

// A failure after the schema change rolls back the table, the columns, the
// index swap and the marker together: the next start repeats the whole step.
func TestTenantsMigrationRollsBackItsStepAndMarker(t *testing.T) {
	db := tenantsDB(t)
	m := migrationByName(t, "tenants")
	rows, schema := accountRows(t, db), accountSchema(t, db)
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	if db.Migrator().HasTable("tenants") {
		t.Fatal("tenants survived the rollback")
	}
	for _, table := range []string{"users", "user_identities"} {
		if db.Migrator().HasColumn(table, "tenant_id") {
			t.Fatalf("%s.tenant_id survived the rollback", table)
		}
	}
	for name, want := range map[string]string{
		legacyUsernameIndex:       "username",
		legacyIdentityIndex:       "source,subject",
		legacyIdentitySourceIndex: "source",
		tenantUsernameIndex:       "",
		tenantUsersIndex:          "",
		tenantIdentityIndex:       "",
		tenantIdentitySourceIndex: "",
	} {
		if got := indexColumns(t, db, name); got != want {
			t.Fatalf("after the rollback index %s columns = %q, want %q", name, got, want)
		}
	}
	// The rebuild's renamed and new tables are gone too: the old tables are
	// back exactly, rows and definitions.
	if got := accountRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the rollback = %v, want %v", got, rows)
	}
	if got := accountSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("account tables after the rollback\n  %v\nwant\n  %v", got, schema)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("markers=%d err=%v, want 0", markers, err)
	}
	if got := tenancyMarkers(t, db); len(got) != 0 {
		t.Fatalf("tenancy marker survived the rollback: %+v", got)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	if got := tenancyMarkers(t, db); len(got) != 1 || got[0].Version != 1 {
		t.Fatalf("tenancy marker after the retry = %+v, want version 1", got)
	}
	if got := accountRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the retry = %v, want %v", got, rows)
	}
	if got := indexColumns(t, db, tenantIdentityIndex); got != "tenant_id,source,subject" {
		t.Fatalf("after the retry %s columns = %q", tenantIdentityIndex, got)
	}
}

// A new database gets the default tenant and the tenant keys from migration
// 257, like an upgraded one, and keeps none of the global keys the earlier
// migrations created.
func TestNewDatabaseHasTheDefaultTenantAndTenantKeys(t *testing.T) {
	st, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB()
	var tenant Tenant
	if err := db.First(&tenant, DefaultTenantID).Error; err != nil || tenant.Slug != DefaultTenantSlug {
		t.Fatalf("default tenant = %+v err=%v", tenant, err)
	}
	if got, err := st.PluginMarkers(); err != nil || len(got) != 4 || got[0].Name != AccountStatesMarker || got[0].Version != AccountStatesMarkerVersion ||
		got[1].Name != MeteringMarker || got[1].Version != MeteringMarkerVersion || got[2].Name != MFAMarker || got[2].Version != MFAMarkerVersion ||
		got[3].Name != TenancyMarker || got[3].Version != OneTenantMarkerVersion {
		t.Fatalf("markers of a new database = %+v err=%v, want the account_states, metering, mfa and tenancy markers only", got, err)
	}
	for name, want := range map[string]string{
		legacyUsernameIndex:       "",
		legacyIdentityIndex:       "",
		legacyIdentitySourceIndex: "",
		tenantUsernameIndex:       "tenant_id,username",
		tenantUsersIndex:          "tenant_id",
		tenantIdentityIndex:       "tenant_id,source,subject",
		tenantIdentitySourceIndex: "tenant_id,source",
	} {
		if got := indexColumns(t, db, name); got != want {
			t.Fatalf("index %s columns = %q, want %q", name, got, want)
		}
	}
}

// One source's links page by id on the per-source index, with no sort of the
// table: a connector's directory sync reads every link of its source.
func TestIdentityPagingUsesTheTenantSourceIndex(t *testing.T) {
	db := tenantsDB(t)
	if err := migrateDB(db, []migration{migrationByName(t, "tenants")}); err != nil {
		t.Fatal(err)
	}
	var plan []struct{ Detail string }
	if err := db.Raw(`EXPLAIN QUERY PLAN SELECT * FROM user_identities WHERE tenant_id = ? AND source = ? AND id > ? ORDER BY id LIMIT ?`,
		DefaultTenantID, "acme", 0, 100).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, tenantIdentitySourceIndex) && !strings.Contains(joined, tenantIdentityIndex) {
		t.Fatalf("paging plan %q uses neither tenant index", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("paging plan %q sorts", joined)
	}
}

// A tenant's accounts list in id order from the per-tenant index, with no
// sort: the console's account list reads every account of the tenant.
func TestListingATenantsAccountsDoesNotSort(t *testing.T) {
	db := tenantsDB(t)
	if err := migrateDB(db, []migration{migrationByName(t, "tenants")}); err != nil {
		t.Fatal(err)
	}
	var plan []struct{ Detail string }
	if err := db.Raw(`EXPLAIN QUERY PLAN SELECT * FROM users WHERE tenant_id = ? ORDER BY id`, DefaultTenantID).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, tenantUsersIndex) || strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("listing plan %q, want %s and no sort", joined, tenantUsersIndex)
	}
}

// accountSchema is the exact SQL of the account tables and their indexes,
// as sqlite_schema holds it, by name. Two databases with the same schema
// here have the same columns, types, defaults, constraints and keys; the
// migration writes the CHECKs in a fixed order (createTableStably), so the
// text is compared as it is.
func accountSchema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct {
		Name string
		SQL  string
	}
	if err := db.Raw(`SELECT name, sql FROM sqlite_schema WHERE tbl_name IN ('users', 'user_identities') AND sql IS NOT NULL ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

// assertAccountTables checks the parts of the account schema ADR 0094
// decision 6 names: tenant_id NOT NULL with its CHECK and no default, the
// local administrators' CHECK as a table constraint, and only the tenant
// keys.
func assertAccountTables(t *testing.T, schema map[string]string) {
	t.Helper()
	for _, table := range []string{"users", "user_identities"} {
		ddl := schema[table]
		if !strings.Contains(ddl, "`tenant_id` integer NOT NULL,") {
			t.Fatalf("%s: tenant_id is not `integer NOT NULL` without a default:\n%s", table, ddl)
		}
		if !strings.Contains(ddl, "CONSTRAINT `"+tenantCheck(table)+"` CHECK (tenant_id > 0)") {
			t.Fatalf("%s: no CHECK (tenant_id > 0):\n%s", table, ddl)
		}
	}
	if !strings.Contains(schema["users"], "CONSTRAINT `chk_users_local_admin_tenant` CHECK (local_admin = 0 OR tenant_id = 1)") {
		t.Fatalf("users: no local administrators' CHECK:\n%s", schema["users"])
	}
	for name, want := range map[string]string{
		tenantUsernameIndex:       "(`tenant_id`,`username`)",
		tenantUsersIndex:          "(`tenant_id`)",
		tenantIdentityIndex:       "(`tenant_id`,`source`,`subject`)",
		tenantIdentitySourceIndex: "(`tenant_id`,`source`)",
	} {
		if !strings.Contains(schema[name], want) {
			t.Fatalf("index %s = %q, want columns %s", name, schema[name], want)
		}
	}
	for _, name := range []string{legacyUsernameIndex, legacyIdentityIndex, legacyIdentitySourceIndex} {
		if ddl, ok := schema[name]; ok {
			t.Fatalf("the global index %s survived: %s", name, ddl)
		}
	}
}

// A database upgraded from release schema 40 and a new database leave
// migration 257 with exactly the same account tables (ADR 0094 decision 6):
// 257 rebuilds them from the entities, so upgraded databases keep no
// default on tenant_id. Both reach 257 through the frozen shapes of
// migration_account_shapes.go; with the live entities the upgrade stopped at
// the first migration that AutoMigrated them, because SQLite cannot add a
// NOT NULL column without a default to rows that exist.
func TestUpgradedAndNewDatabasesHaveTheSameAccountSchema(t *testing.T) {
	path := historicalLineageDB(t, "benchmark_lineage_v40.sql",
		"INSERT INTO users (id, username, role) VALUES (7, 'admin', 'admin')")
	upgraded, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading a schema-40 database: %v", err)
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
	var tenant TenantID
	if err := upgraded.DB().Raw("SELECT tenant_id FROM users WHERE id = 7").Scan(&tenant).Error; err != nil || tenant != DefaultTenantID {
		t.Fatalf("the schema-40 admin is in tenant %d (%v), want the default tenant", tenant, err)
	}
}

// A row that forgets its tenant is refused by the database itself, so the
// refusal holds in production, where the test-only check of ADR 0094
// decision 5 is not compiled in. GORM writes the zero TenantID because the
// entity has no default (decision 6).
func TestAnInsertWithoutATenantIsRefusedByTheCheck(t *testing.T) {
	st, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB()
	err = db.Create(&User{Username: "nobody", Role: "user"}).Error
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("a user without a tenant = %v, want the CHECK refusal", err)
	}
	err = db.Create(&UserIdentity{UserID: 1, Source: "acme", Subject: "a"}).Error
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("an identity without a tenant = %v, want the CHECK refusal", err)
	}
	assertTenantIsRequired(t, db)
	if err := db.Create(&User{TenantID: DefaultTenantID, Username: "somebody", Role: "user"}).Error; err != nil {
		t.Fatalf("a user with its tenant: %v", err)
	}
}

// A local administrator is an account of the default tenant (ADR 0094
// decision 3), so the floor of enabled local administrators, counted in the
// default tenant, is the whole installation's. The database refuses a local
// administrator in any other tenant, whether written or moved there.
func TestOnlyTheDefaultTenantHasLocalAdministrators(t *testing.T) {
	st, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB()
	err = db.Create(&User{TenantID: 2, Username: "root", Role: "admin", LocalAdmin: true}).Error
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("a local administrator in tenant 2 = %v, want the CHECK refusal", err)
	}
	member := &User{TenantID: 2, Username: "ops", Role: "admin"}
	if err := db.Create(member).Error; err != nil {
		t.Fatalf("an administrator in tenant 2 who is not a local one: %v", err)
	}
	err = db.Model(&User{}).Where("id = ?", member.ID).Update("local_admin", true).Error
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("making tenant 2's administrator a local one = %v, want the CHECK refusal", err)
	}
	if err := db.Create(&User{TenantID: DefaultTenantID, Username: "root", Role: "admin", LocalAdmin: true}).Error; err != nil {
		t.Fatalf("a local administrator in the default tenant: %v", err)
	}
}

// A raw insert into a tenant-owned table names tenant_id. The import copies
// every column of a source at the current schema, so it does today; a source
// table without the column is refused at the statement, before the
// database's NOT NULL would refuse its first row.
func TestARawInsertIntoATenantTableNamesItsTenant(t *testing.T) {
	if err := writesTenant("users", []string{"id", "username", "role"}); err == nil {
		t.Fatal("copying users without tenant_id was allowed")
	}
	if err := writesTenant("user_identities", []string{"id", "tenant_id", "source", "subject"}); err != nil {
		t.Fatalf("copying user_identities with tenant_id: %v", err)
	}
	if err := writesTenant("nodes", []string{"id", "name"}); err != nil {
		t.Fatalf("a table that is not tenant-owned: %v", err)
	}
	err := copySQLiteImportTable(context.Background(), nil, nil, sqliteImportTable{name: "users", columns: []string{"id", "username"}})
	if err == nil || !strings.Contains(err.Error(), "tenant_id") {
		t.Fatalf("the import copying users without tenant_id = %v, want a refusal", err)
	}
}
