package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestCredentialTenants|TestEveryUpgradePathEndsWithTheNewCredentialSchema|TestCredentialsMadeBeforeTheirTenant|TestPerTenantCredentialReads' ./internal/server/store/

// credentialTables are the tables migration 310 rebuilds.
var credentialTables = []string{"management_sessions", "platform_tokens", "sign_in_tickets"}

// seedCredentialRows writes, into a database before migration 310, two
// sessions, two platform tokens (3 and 5, with 4 given out and deleted so
// the sequence is ahead of the rows) and one sign-in ticket, in the shapes
// the tables have from the migrations that create them, into each of the
// tables that exists.
func seedCredentialRows(t *testing.T, db *gorm.DB) {
	t.Helper()
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	create := func(row any) {
		t.Helper()
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seeding %T: %v", row, err)
		}
	}
	if db.Migrator().HasTable("management_sessions") {
		create(&managementSessionsV140{TokenHash: "session-a", UserID: 1, CreatedAt: at, ExpiresAt: at.Add(time.Hour), AbsoluteExpiresAt: at.Add(2 * time.Hour)})
		create(&managementSessionsV140{TokenHash: "session-b", UserID: 2, CreatedAt: at, ExpiresAt: at.Add(time.Hour), AbsoluteExpiresAt: at.Add(2 * time.Hour)})
	}
	if db.Migrator().HasTable("platform_tokens") {
		for _, id := range []uint{3, 4, 5} {
			create(&platformTokensV137{ID: id, UserID: 1, Name: fmt.Sprint("token-", id), Prefix: "gwp_x", Hash: fmt.Sprint("hash-", id), Scope: PlatformTokenRead, CreatedAt: at})
		}
		if err := db.Exec(`DELETE FROM platform_tokens WHERE id = 4`).Error; err != nil {
			t.Fatal(err)
		}
	}
	if db.Migrator().HasTable("sign_in_tickets") {
		create(&signInTicketsV253{TokenHash: "ticket-a", UserID: 1, IdentityID: 7, Source: "acme", Handle: testHandle, ExpiresAt: at.Add(time.Minute)})
	}
}

// credentialSchema is the exact SQL of the three tables and their indexes,
// by name, as resourceSchema is for the resource tables.
func credentialSchema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct {
		Name string
		SQL  string
	}
	if err := db.Raw(`SELECT name, sql FROM sqlite_schema WHERE tbl_name IN ('management_sessions', 'platform_tokens', 'sign_in_tickets') AND sql IS NOT NULL ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

// credentialRows is every row of the three tables, in the columns every
// schema the seed writes has, in key order.
func credentialRows(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 's|' || token_hash || '|' || user_id || '|' || expires_at || '|' || absolute_expires_at FROM management_sessions ORDER BY token_hash`,
		`SELECT 'p|' || id || '|' || user_id || '|' || name || '|' || hash || '|' || scope FROM platform_tokens ORDER BY id`,
		`SELECT 't|' || token_hash || '|' || user_id || '|' || identity_id || '|' || source || '|' || expires_at FROM sign_in_tickets ORDER BY token_hash`,
	} {
		var rows []string
		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		out = append(out, rows...)
	}
	return out
}

// assertCredentialTables checks what ADR 0094 decisions 4 and 6 say of the
// rebuilt tables: tenant_id NOT NULL with its CHECK and no default on all
// three, the per-tenant indexes, and the keys by hash kept.
func assertCredentialTables(t *testing.T, schema map[string]string) {
	t.Helper()
	for _, table := range credentialTables {
		ddl := schema[table]
		if !strings.Contains(ddl, "`tenant_id` integer NOT NULL,") {
			t.Fatalf("%s: tenant_id is not `integer NOT NULL` without a default:\n%s", table, ddl)
		}
		if !strings.Contains(ddl, "CONSTRAINT `"+tenantCheck(table)+"` CHECK (tenant_id > 0)") {
			t.Fatalf("%s: no CHECK (tenant_id > 0):\n%s", table, ddl)
		}
	}
	for _, key := range []string{"management_sessions", "sign_in_tickets"} {
		if !strings.Contains(schema[key], "PRIMARY KEY (`token_hash`)") {
			t.Fatalf("%s is not keyed by token_hash:\n%s", key, schema[key])
		}
	}
	if !strings.Contains(schema["platform_tokens"], "`id` integer PRIMARY KEY AUTOINCREMENT") {
		t.Fatalf("platform_tokens lost its AUTOINCREMENT id:\n%s", schema["platform_tokens"])
	}
	for name, want := range map[string]string{
		"idx_management_sessions_tenant":  "(`tenant_id`)",
		"idx_management_sessions_user_id": "(`user_id`)",
		"idx_platform_tokens_tenant_user": "(`tenant_id`,`user_id`)",
		"idx_platform_tokens_hash":        "UNIQUE INDEX `idx_platform_tokens_hash` ON `platform_tokens`(`hash`)",
		"idx_sign_in_tickets_expires_at":  "(`expires_at`)",
	} {
		if !strings.Contains(schema[name], want) {
			t.Fatalf("index %s = %q, want %s", name, schema[name], want)
		}
	}
}

// The migration puts every existing session, platform token and sign-in
// ticket in the default tenant, copies every row and value, keeps the
// AUTOINCREMENT record of platform_tokens, and builds the tables the
// entities describe; applying it again changes nothing and leaves one
// marker.
func TestCredentialTenantsMigrationPutsCredentialsInTheDefaultTenant(t *testing.T) {
	m := migrationByName(t, "credential_tenants")
	if m.Version != 310 || LatestMigration(false) < m.Version {
		t.Fatalf("credential_tenants is migration %d, want 310 at or before the head (%d)", m.Version, LatestMigration(false))
	}
	_, db := databaseThrough(t, m.Version-1)
	seedCredentialRows(t, db)
	before := credentialRows(t, db)
	if len(before) != 5 {
		t.Fatalf("seeded rows = %v, want 5", before)
	}
	if seq := sequenceOf(t, db, "platform_tokens"); seq != 5 {
		t.Fatalf("seed sequence = %d, want 5", seq)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if after := credentialRows(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed by the rebuild:\nbefore %v\nafter  %v", before, after)
	}
	assertCredentialTables(t, credentialSchema(t, db))
	for _, table := range credentialTables {
		var others int64
		if err := db.Raw(`SELECT COUNT(*) FROM ` + table + ` WHERE tenant_id IS NOT 1`).Scan(&others).Error; err != nil || others != 0 {
			t.Fatalf("%d rows of %s are outside the default tenant (%v)", others, table, err)
		}
	}
	if got := sequenceOf(t, db, "platform_tokens"); got != 5 {
		t.Fatalf("platform_tokens sequence = %d, want 5", got)
	}
	var stale int64
	if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE name LIKE '%_before_tenants%'`).Scan(&stale).Error; err != nil || stale != 0 {
		t.Fatalf("renamed tables or their indexes left behind = %d (%v)", stale, err)
	}

	schema := credentialSchema(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(addCredentialTenants); err != nil {
		t.Fatalf("applying the step again: %v", err)
	}
	if got := credentialSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("a second run changed the schema:\n  %v\nwant\n  %v", got, schema)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("markers=%d err=%v", markers, err)
	}
	if got := credentialRows(t, db); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("rows after a second run = %v, want %v", got, before)
	}
}

// A failure after the rebuild rolls back the tables, their rows, indexes and
// sequence and the marker together: the next start repeats the whole step.
func TestCredentialTenantsMigrationRollsBackItsStepAndMarker(t *testing.T) {
	m := migrationByName(t, "credential_tenants")
	_, db := databaseThrough(t, m.Version-1)
	seedCredentialRows(t, db)
	rows, schema := credentialRows(t, db), credentialSchema(t, db)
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
	for _, table := range credentialTables {
		if db.Migrator().HasColumn(table, "tenant_id") {
			t.Fatalf("%s.tenant_id survived the rollback", table)
		}
	}
	if got := credentialSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("tables after the rollback\n  %v\nwant\n  %v", got, schema)
	}
	if got := credentialRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the rollback = %v, want %v", got, rows)
	}
	if got := sequenceOf(t, db, "platform_tokens"); got != 5 {
		t.Fatalf("platform_tokens sequence after the rollback = %d, want 5", got)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("markers=%d err=%v, want 0", markers, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	assertCredentialTables(t, credentialSchema(t, db))
	if got := credentialRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the retry = %v, want %v", got, rows)
	}
}

// Whatever schema a database comes from (a legacy v1 database, or one left
// just before the migrations that create these tables, which now create
// them in frozen shapes, or just before 310), it leaves the upgrade with
// exactly the credential tables of a new database, its rows in the default
// tenant and the token sequence kept; a row that leaves the tenant out is
// refused by the database itself.
func TestEveryUpgradePathEndsWithTheNewCredentialSchema(t *testing.T) {
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	want := credentialSchema(t, fresh.DB())
	assertCredentialTables(t, want)

	paths := map[string]func(*testing.T) string{"legacy v1": legacyV1ResourceDatabase}
	for _, v := range []int{137, 140, 253, 310} {
		paths[fmt.Sprintf("before %d", v)] = func(t *testing.T) string {
			path, db := databaseThrough(t, v-1)
			seedCredentialRows(t, db)
			closeGorm(t, db)
			return path
		}
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			st, err := Open(path(t), bus.New())
			if err != nil {
				t.Fatalf("upgrading: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			db := st.DB()
			if got := credentialSchema(t, db); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("upgraded credential schema\n  %v\nnew credential schema\n  %v", got, want)
			}
			var tenants []TenantID
			if err := db.Raw(`SELECT tenant_id FROM management_sessions UNION ALL SELECT tenant_id FROM platform_tokens UNION ALL SELECT tenant_id FROM sign_in_tickets`).Scan(&tenants).Error; err != nil {
				t.Fatal(err)
			}
			for _, tenant := range tenants {
				if tenant != DefaultTenantID {
					t.Fatalf("an upgraded row is in tenant %d, want the default tenant", tenant)
				}
			}
			if name == "before 310" {
				if len(tenants) != 5 {
					t.Fatalf("the upgrade kept %d rows, want 5", len(tenants))
				}
				if got := sequenceOf(t, db, "platform_tokens"); got != 5 {
					t.Fatalf("platform_tokens sequence after the upgrade = %d, want 5", got)
				}
			}
			assertCredentialTenantIsRequired(t, db)
		})
	}
}

// assertCredentialTenantIsRequired checks that every way of writing a
// credential row that leaves the tenant out is refused by the database.
func assertCredentialTenantIsRequired(t *testing.T, db *gorm.DB) {
	t.Helper()
	later := time.Now().UTC().Add(time.Hour)
	for what, err := range map[string]error{
		"a raw session without tenant_id": db.Exec(`INSERT INTO management_sessions (token_hash, user_id) VALUES ('raw', 1)`).Error,
		"a raw token without tenant_id":   db.Exec(`INSERT INTO platform_tokens (user_id, hash) VALUES (1, 'raw')`).Error,
		"a raw ticket without tenant_id":  db.Exec(`INSERT INTO sign_in_tickets (token_hash, user_id, identity_id, source, handle, expires_at) VALUES ('raw', 1, 1, 'acme', 'h', '2026-12-01')`).Error,
		"a session Create that omits it":  db.Omit("tenant_id").Create(&ManagementSession{TokenHash: "omit", TenantID: DefaultTenantID, UserID: 1, ExpiresAt: later, AbsoluteExpiresAt: later}).Error,
	} {
		if err == nil || !strings.Contains(err.Error(), "NOT NULL constraint failed") {
			t.Fatalf("%s = %v, want the NOT NULL refusal", what, err)
		}
	}
	for what, err := range map[string]error{
		"a session with a zero tenant": db.Create(&ManagementSession{TokenHash: "zero", UserID: 1, ExpiresAt: later, AbsoluteExpiresAt: later}).Error,
		"a token with a zero tenant":   db.Create(&PlatformToken{UserID: 1, Hash: "zero", Scope: PlatformTokenRead}).Error,
		"a ticket with a zero tenant":  db.Create(&SignInTicket{TokenHash: "zero", UserID: 1, IdentityID: 1, Source: "acme", Handle: "h", ExpiresAt: later}).Error,
	} {
		if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Fatalf("%s = %v, want the CHECK refusal", what, err)
		}
	}
}

// A session and a platform token made before migration 310 still
// authenticate after it, as the account they were made for: nobody is
// signed out by the upgrade, and no token changes.
func TestCredentialsMadeBeforeTheirTenantStillAuthenticate(t *testing.T) {
	path, db := databaseThrough(t, 309)
	hash, err := auth.HashPassword("gpuworks-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO users (id, tenant_id, username, password_hash, role, local_admin) VALUES (1, 1, 'admin', ?, 'admin', 1)`, hash).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := db.Create(&managementSessionsV140{TokenHash: HashToken("before-310"), UserID: 1, CreatedAt: now, ExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(2 * time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	full, prefix := auth.NewPlatformToken()
	if err := db.Create(&platformTokensV137{UserID: 1, Name: "ci", Prefix: prefix, Hash: auth.HashPlatformToken(full), Scope: PlatformTokenWrite, CreatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	closeGorm(t, db)

	st, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u, session, err := st.ManagementSessionByHash(HashToken("before-310"))
	if err != nil || u.ID != 1 || session.TenantID != DefaultTenantID {
		t.Fatalf("the session from before 310 = %+v, %+v, %v; want the admin's, in the default tenant", u, session, err)
	}
	token, owner, err := st.VerifyPlatformToken(full)
	if err != nil || owner.ID != 1 || token.TenantID != DefaultTenantID || token.Scope != PlatformTokenWrite {
		t.Fatalf("the token from before 310 = %+v, %+v, %v; want the admin's write token, in the default tenant", token, owner, err)
	}
}

// A tenant's platform tokens of one account list newest first from the
// per-tenant index with no sort, and a tenant's sessions are found by their
// tenant from an index, not a scan of the table.
func TestPerTenantCredentialReadsDoNotSort(t *testing.T) {
	st, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB()
	for _, c := range []struct {
		query, index string
		args         []any
	}{
		{`SELECT * FROM platform_tokens WHERE tenant_id = ? AND user_id = ? ORDER BY id desc`, "idx_platform_tokens_tenant_user", []any{DefaultTenantID, 1}},
		{`SELECT token_hash FROM management_sessions WHERE tenant_id = ?`, "idx_management_sessions_tenant", []any{DefaultTenantID}},
	} {
		plan := queryPlan(t, db, c.query, c.args)
		if !strings.Contains(plan, c.index) || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN platform_tokens") || strings.Contains(plan, "SCAN management_sessions") {
			t.Fatalf("%s: plan %q, want %s and no scan or sort", c.query, plan, c.index)
		}
	}
}
