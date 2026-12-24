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

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestDeploymentTenants|TestEveryUpgradePathEndsWithTheNewResourceSchema|TestPerTenant|TestAnUpgradeThatRanMigration266First' ./internal/server/store/

// resourceTables are the tables migration 265 rebuilds.
var resourceTables = []string{"deployments", "deleted_deployments", "instances"}

// databaseThrough is a file database migrated through every migration up to
// and including last: the database a release at that schema leaves.
func databaseThrough(t *testing.T, last int) (string, *gorm.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db := openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	var through []migration
	for _, m := range plainMigrations {
		if m.Version <= last {
			through = append(through, m)
		}
	}
	if err := migrateDB(db, through); err != nil {
		t.Fatalf("migrating to %d: %v", last, err)
	}
	return path, db
}

// seedResourceRows writes, into a database before migration 265, two
// deployments (7 and 9, with 8 given out and deleted so the sequence is
// ahead of the rows), one deleted deployment (8) and two instances (11 and
// 13, with 12 deleted), in whatever columns the tables have at that schema.
func seedResourceRows(t *testing.T, db *gorm.DB) {
	t.Helper()
	exec := func(stmt string) {
		t.Helper()
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if db.Migrator().HasTable("deployments") {
		exec(`INSERT INTO deployments (id, name, served_name) VALUES (7, 'chat', 'chat'), (8, 'gone', 'gone'), (9, 'code', 'code')`)
		exec(`DELETE FROM deployments WHERE id = 8`)
	}
	if db.Migrator().HasTable("deleted_deployments") {
		exec(`INSERT INTO deleted_deployments (id, name, served_name, deleted_at) VALUES (8, 'gone', 'gone', '2026-11-01 00:00:00')`)
	}
	if db.Migrator().HasTable("instances") {
		exec(`INSERT INTO instances (id, uuid, deployment_id) VALUES (11, 'inst-11', 7), (12, 'inst-12', 7), (13, 'inst-13', 9)`)
		exec(`DELETE FROM instances WHERE id = 12`)
	}
}

// resourceSchema is the exact SQL of the rebuilt tables and their indexes,
// by name, as accountSchema is for the account tables.
func resourceSchema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct {
		Name string
		SQL  string
	}
	if err := db.Raw(`SELECT name, sql FROM sqlite_schema WHERE tbl_name IN ('deployments', 'deleted_deployments', 'instances') AND sql IS NOT NULL ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

// resourceRows is every row of the rebuilt tables, in the columns every
// schema the seed writes has, in id order.
func resourceRows(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'd|' || id || '|' || coalesce(name, '') || '|' || coalesce(served_name, '') FROM deployments ORDER BY id`,
		`SELECT 'x|' || id || '|' || coalesce(name, '') || '|' || coalesce(deleted_at, '') FROM deleted_deployments ORDER BY id`,
		`SELECT 'i|' || id || '|' || uuid || '|' || deployment_id FROM instances ORDER BY id`,
	} {
		var rows []string
		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		out = append(out, rows...)
	}
	return out
}

// assertResourceTables checks what ADR 0099 decision 3 says of the rebuilt
// tables: tenant_id NOT NULL with its CHECK and no default on all three,
// owner_account_id NOT NULL with neither a default nor a CHECK, and the
// per-tenant indexes of decision 3 (ADR 0094 decision 5).
func assertResourceTables(t *testing.T, schema map[string]string) {
	t.Helper()
	for _, table := range resourceTables {
		ddl := schema[table]
		if !strings.Contains(ddl, "`tenant_id` integer NOT NULL,") {
			t.Fatalf("%s: tenant_id is not `integer NOT NULL` without a default:\n%s", table, ddl)
		}
		if !strings.Contains(ddl, "CONSTRAINT `"+tenantCheck(table)+"` CHECK (tenant_id > 0)") {
			t.Fatalf("%s: no CHECK (tenant_id > 0):\n%s", table, ddl)
		}
	}
	if ddl := schema["deployments"]; !strings.Contains(ddl, "`owner_account_id` integer NOT NULL,") || strings.Contains(ddl, "owner_account_id >") {
		t.Fatalf("deployments: owner_account_id is not `integer NOT NULL` without a default and without a CHECK:\n%s", ddl)
	}
	for name, want := range map[string]string{
		"idx_deployments_tenant":             "(`tenant_id`)",
		"idx_deployments_tenant_served_name": "(`tenant_id`,`served_name`)",
		"idx_deployments_tenant_owner":       "(`tenant_id`,`owner_account_id`)",
		"idx_instances_tenant":               "(`tenant_id`)",
		"idx_deployments_image":              "(`image`)",
		"idx_instances_uuid":                 "(`uuid`)",
	} {
		if !strings.Contains(schema[name], want) {
			t.Fatalf("index %s = %q, want columns %s", name, schema[name], want)
		}
	}
}

func sequenceOf(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var seq []int64
	if err := db.Raw(`SELECT seq FROM sqlite_sequence WHERE name = ?`, table).Scan(&seq).Error; err != nil {
		t.Fatal(err)
	}
	if len(seq) == 0 {
		return 0
	}
	return seq[0]
}

// The migration puts every existing deployment, deleted deployment and
// instance in the default tenant, gives the deployments owner 0 (none
// recorded), copies every row and value, keeps the AUTOINCREMENT records,
// and builds the tables the entities describe; applying it again changes
// nothing and leaves one marker.
func TestDeploymentTenantsMigrationPutsResourcesInTheDefaultTenant(t *testing.T) {
	m := migrationByName(t, "deployment_tenants")
	if m.Version != 265 || LatestMigration(false) < m.Version {
		t.Fatalf("deployment_tenants is migration %d, want 265 at or before the head (%d)", m.Version, LatestMigration(false))
	}
	_, db := databaseThrough(t, m.Version-1)
	seedResourceRows(t, db)
	before := resourceRows(t, db)
	seqDeployments, seqInstances := sequenceOf(t, db, "deployments"), sequenceOf(t, db, "instances")
	if seqDeployments != 9 || seqInstances != 13 {
		t.Fatalf("seed sequences = %d, %d; want 9 and 13", seqDeployments, seqInstances)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if after := resourceRows(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed by the rebuild:\nbefore %v\nafter  %v", before, after)
	}
	assertResourceTables(t, resourceSchema(t, db))
	for _, table := range resourceTables {
		var others int64
		if err := db.Raw(`SELECT COUNT(*) FROM ` + table + ` WHERE tenant_id IS NOT 1`).Scan(&others).Error; err != nil || others != 0 {
			t.Fatalf("%d rows of %s are outside the default tenant (%v)", others, table, err)
		}
	}
	var owners []uint
	if err := db.Raw(`SELECT DISTINCT owner_account_id FROM deployments`).Scan(&owners).Error; err != nil || fmt.Sprint(owners) != "[0]" {
		t.Fatalf("owners of the deployments from before owners = %v (%v), want [0]", owners, err)
	}
	if got := sequenceOf(t, db, "deployments"); got != seqDeployments {
		t.Fatalf("deployments sequence = %d, want %d", got, seqDeployments)
	}
	if got := sequenceOf(t, db, "instances"); got != seqInstances {
		t.Fatalf("instances sequence = %d, want %d", got, seqInstances)
	}
	var stale int64
	if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE name LIKE '%_before_tenants%'`).Scan(&stale).Error; err != nil || stale != 0 {
		t.Fatalf("renamed tables or their indexes left behind = %d (%v)", stale, err)
	}

	schema := resourceSchema(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(addDeploymentTenants); err != nil {
		t.Fatalf("applying the step again: %v", err)
	}
	if got := resourceSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("a second run changed the schema:\n  %v\nwant\n  %v", got, schema)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("markers=%d err=%v", markers, err)
	}
	if got := resourceRows(t, db); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("rows after a second run = %v, want %v", got, before)
	}
}

// A failure after the rebuild rolls back the tables, their rows, indexes and
// sequences and the marker together: the next start repeats the whole step.
func TestDeploymentTenantsMigrationRollsBackItsStepAndMarker(t *testing.T) {
	m := migrationByName(t, "deployment_tenants")
	_, db := databaseThrough(t, m.Version-1)
	seedResourceRows(t, db)
	rows, schema := resourceRows(t, db), resourceSchema(t, db)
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
	for _, table := range resourceTables {
		if db.Migrator().HasColumn(table, "tenant_id") {
			t.Fatalf("%s.tenant_id survived the rollback", table)
		}
	}
	if got := resourceSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("tables after the rollback\n  %v\nwant\n  %v", got, schema)
	}
	if got := resourceRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the rollback = %v, want %v", got, rows)
	}
	if got := sequenceOf(t, db, "deployments"); got != 9 {
		t.Fatalf("deployments sequence after the rollback = %d, want 9", got)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("markers=%d err=%v, want 0", markers, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	assertResourceTables(t, resourceSchema(t, db))
	if got := resourceRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the retry = %v, want %v", got, rows)
	}
}

// legacyV1ResourceDatabase is a database from before schema versions with
// deployments and instances, which the baseline migration adopts.
func legacyV1ResourceDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db := openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	for _, stmt := range []string{
		"CREATE TABLE `deployments` (`id` integer PRIMARY KEY AUTOINCREMENT,`name` text,`model_id` integer,`node_id` integer,`served_name` text,`engine` text,`state` text,`created_at` datetime,`updated_at` datetime)",
		"CREATE TABLE `instances` (`id` integer PRIMARY KEY AUTOINCREMENT,`uuid` text,`deployment_id` integer,`node_id` integer,`state` text,`created_at` datetime,`updated_at` datetime)",
		"CREATE UNIQUE INDEX `idx_instances_uuid` ON `instances`(`uuid`)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	seedResourceRows(t, db)
	closeGorm(t, db)
	return path
}

// rewrittenResourceMigrations are the migrations that ran AutoMigrate on
// Deployment, Instance or DeletedDeployment on existing tables and now run
// it on the frozen shapes (migration_resource_shapes.go, ADR 0094 decision
// 6): an upgrade from just before each of them must still get through.
var rewrittenResourceMigrations = []int{1, 9, 10, 11, 12, 28, 30, 31, 32, 35, 40, 50, 57, 66, 70, 72, 170}

// Whatever schema a database comes from (a legacy v1 database, or one left
// just before any migration that touched these tables with the live
// entities, or just before 265), it leaves the upgrade with exactly the
// deployments, deleted_deployments and instances of a new database, its
// rows in the default tenant and its sequences kept.
func TestEveryUpgradePathEndsWithTheNewResourceSchema(t *testing.T) {
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	want := resourceSchema(t, fresh.DB())
	assertResourceTables(t, want)

	paths := map[string]func(*testing.T) string{"legacy v1": legacyV1ResourceDatabase}
	// Before the baseline there are no tables: the legacy database is that
	// path.
	for _, v := range append(rewrittenResourceMigrations[1:], 265) {
		paths[fmt.Sprintf("before %d", v)] = func(t *testing.T) string {
			path, db := databaseThrough(t, v-1)
			seedResourceRows(t, db)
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
			if got := resourceSchema(t, db); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("upgraded resource schema\n  %v\nnew resource schema\n  %v", got, want)
			}
			var tenants []TenantID
			if err := db.Raw(`SELECT tenant_id FROM deployments UNION ALL SELECT tenant_id FROM instances UNION ALL SELECT tenant_id FROM deleted_deployments`).Scan(&tenants).Error; err != nil {
				t.Fatal(err)
			}
			for _, tenant := range tenants {
				if tenant != DefaultTenantID {
					t.Fatalf("an upgraded row is in tenant %d, want the default tenant", tenant)
				}
			}
			if n := len(tenants); n == 0 {
				t.Fatal("the upgrade kept no row")
			}
			if got := sequenceOf(t, db, "deployments"); got < 9 {
				t.Fatalf("deployments sequence after the upgrade = %d, want at least 9", got)
			}
			assertResourceTenantIsRequired(t, db)
		})
	}
}

// assertResourceTenantIsRequired checks that every way of writing a row of
// the rebuilt tables that leaves the tenant out is refused by the database
// itself, as assertTenantIsRequired does for accounts, and that a raw insert
// of a deployment without an owner is refused by NOT NULL.
func assertResourceTenantIsRequired(t *testing.T, db *gorm.DB) {
	t.Helper()
	for what, err := range map[string]error{
		"a raw deployment without tenant_id":  db.Exec(`INSERT INTO deployments (name, owner_account_id) VALUES ('raw', 1)`).Error,
		"a raw deployment without its owner":  db.Exec(`INSERT INTO deployments (name, tenant_id) VALUES ('raw', 1)`).Error,
		"a raw instance without tenant_id":    db.Exec(`INSERT INTO instances (uuid, deployment_id) VALUES ('raw', 7)`).Error,
		"a raw deleted deployment, no tenant": db.Exec(`INSERT INTO deleted_deployments (id, name) VALUES (99, 'raw')`).Error,
		"a deployment Create that omits it":   db.Omit("tenant_id").Create(&Deployment{TenantID: DefaultTenantID, OwnerAccountID: 1, Name: "omit"}).Error,
		"an instance Create from a map":       db.Model(&Instance{}).Create(map[string]any{"uuid": "map", "deployment_id": 7}).Error,
	} {
		if err == nil || !strings.Contains(err.Error(), "NOT NULL constraint failed") {
			t.Fatalf("%s = %v, want the NOT NULL refusal", what, err)
		}
	}
	for what, err := range map[string]error{
		"a deployment with a zero tenant": db.Create(&Deployment{OwnerAccountID: 1, Name: "zero"}).Error,
		"an instance with a zero tenant":  db.Create(&Instance{UUID: "zero", DeploymentID: 7}).Error,
	} {
		if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Fatalf("%s = %v, want the CHECK refusal", what, err)
		}
	}
}

// A tenant's deployments and instances list in id order, newest first,
// from the per-tenant indexes with no sort; an account's deployments are
// counted (ADR 0102) and a served name is checked free (servedNameFree) by
// an index each, not a scan of the table.
func TestPerTenantListsAndCountsDoNotSort(t *testing.T) {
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
		{`SELECT * FROM deployments WHERE tenant_id = ? ORDER BY id desc`, "idx_deployments_tenant", []any{DefaultTenantID}},
		{`SELECT * FROM instances WHERE tenant_id = ? ORDER BY id desc`, "idx_instances_tenant", []any{DefaultTenantID}},
		{`SELECT count(*) FROM deployments WHERE tenant_id = ? AND owner_account_id = ?`, "idx_deployments_tenant_owner", []any{DefaultTenantID, 1}},
		{`SELECT id, name FROM deployments WHERE tenant_id = ? AND served_name = ? AND desired_state <> ? ORDER BY id LIMIT 1`, "idx_deployments_tenant_served_name", []any{DefaultTenantID, "chat", "deleting"}},
		{`SELECT * FROM instances WHERE tenant_id = ? AND uuid = ? LIMIT 1`, "idx_instances_uuid", []any{DefaultTenantID, "inst-1"}},
	} {
		plan := queryPlan(t, db, c.query, c.args)
		if !strings.Contains(plan, c.index) || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN deployments") || strings.Contains(plan, "SCAN instances") {
			t.Fatalf("%s: plan %q, want %s and no scan or sort", c.query, plan, c.index)
		}
	}
}

// A database can run migration 266 before 265: a build from master between
// the two added the launch configuration time first. The core runner applies
// every version it has not recorded, so 265 still rebuilds the tables, and
// the rebuild carries the column and its values over, leaving the schema of
// a new database (where 265 creates the column and 266 finds it there).
func TestAnUpgradeThatRanMigration266FirstKeepsItsLaunchConfigTimes(t *testing.T) {
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	want := resourceSchema(t, fresh.DB())

	path, db := databaseThrough(t, 264)
	seedResourceRows(t, db)
	if err := migrateDB(db, []migration{migrationByVersion(t, 266)}); err != nil {
		t.Fatalf("migration 266 before 265: %v", err)
	}
	if err := db.Exec(`UPDATE deployments SET launch_config_changed_at = '2026-12-07 10:00:00' WHERE id = 7`).Error; err != nil {
		t.Fatal(err)
	}
	closeGorm(t, db)

	st, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if got := resourceSchema(t, st.DB()); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("upgraded resource schema\n  %v\nnew resource schema\n  %v", got, want)
	}
	var rows []struct {
		ID                    uint
		TenantID              TenantID
		LaunchConfigChangedAt *string
	}
	if err := st.DB().Raw(`SELECT id, tenant_id, launch_config_changed_at FROM deployments ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != 7 || rows[0].LaunchConfigChangedAt == nil || !strings.HasPrefix(*rows[0].LaunchConfigChangedAt, "2026-12-07") || rows[1].LaunchConfigChangedAt != nil {
		t.Fatalf("deployments after the upgrade = %+v, want 7's launch configuration time kept and 9's unknown", rows)
	}
	for _, row := range rows {
		if row.TenantID != DefaultTenantID {
			t.Fatalf("deployment %d is in tenant %d, want the default tenant", row.ID, row.TenantID)
		}
	}
	var markers []int
	if err := st.DB().Raw(`SELECT version FROM schema_migrations WHERE version IN (265, 266) ORDER BY version`).Scan(&markers).Error; err != nil || fmt.Sprint(markers) != "[265 266]" {
		t.Fatalf("markers = %v err=%v, want both", markers, err)
	}
}
