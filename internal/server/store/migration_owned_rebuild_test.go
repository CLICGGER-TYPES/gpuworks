package store

import (
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// ownedRebuild describes one migration that gives tenant-owned tables their
// tenant by rebuilding them (ADR 0099 decision 3), for the checks every such
// migration takes: the resulting schema, an idempotent re-open, an injected
// failure rolling back tables, rows, sequences and marker together, the
// AUTOINCREMENT high-water marks, every upgrade path ending with the schema
// of a new database, and the per-tenant query plans.
type ownedRebuild struct {
	name    string
	version int
	tables  []string
	// seed writes rows into a database before the rebuild, in whatever
	// columns its tables have at that schema; it skips a table that does
	// not exist yet.
	seed func(t *testing.T, db *gorm.DB)
	// rows reads every row of the tables in the columns every seeded schema
	// has, in a stable order.
	rows []string
	// sequences are the AUTOINCREMENT records the seed leaves.
	sequences map[string]int64
	// indexes are the per-tenant indexes of decision 3 and the earlier
	// indexes the rebuild must keep, with their columns.
	indexes map[string]string
	// headIndexes, when set, are the indexes a database at the head has
	// instead, because a later migration replaced some of indexes (as
	// migration 324 widens usage's per-tenant ones to the page order).
	headIndexes map[string]string
	// rewritten are the historical migrations that ran AutoMigrate on these
	// entities and now run it on frozen shapes: an upgrade from just before
	// each must still get through.
	rewritten []int
	// legacy, when set, writes a database from before schema versions with
	// these tables, which the baseline adopts.
	legacy func(t *testing.T) string
	// plans are queries a tenant runs per request, each with the index its
	// plan must use without a scan or a sort.
	plans []ownedPlan
	// apply is the migration's step, for applying it again by hand.
	apply func(*gorm.DB) error
}

type ownedPlan struct {
	query, index string
	args         []any
}

func (o ownedRebuild) schema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct {
		Name string
		SQL  string
	}
	in := "'" + strings.Join(o.tables, "','") + "'"
	if err := db.Raw(`SELECT name, sql FROM sqlite_schema WHERE tbl_name IN (` + in + `) AND sql IS NOT NULL ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

func (o ownedRebuild) readRows(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var out []string
	for _, q := range o.rows {
		var rows []string
		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		out = append(out, rows...)
	}
	return out
}

// assertTables checks tenant_id NOT NULL with its CHECK and no default on
// every table, and the indexes.
func (o ownedRebuild) assertTables(t *testing.T, schema map[string]string) {
	t.Helper()
	o.assertTablesWith(t, schema, o.indexes)
}

// assertHeadTables is assertTables on a database at the head.
func (o ownedRebuild) assertHeadTables(t *testing.T, schema map[string]string) {
	t.Helper()
	indexes := o.indexes
	if o.headIndexes != nil {
		indexes = o.headIndexes
	}
	o.assertTablesWith(t, schema, indexes)
}

func (o ownedRebuild) assertTablesWith(t *testing.T, schema map[string]string, indexes map[string]string) {
	t.Helper()
	for _, table := range o.tables {
		ddl := schema[table]
		if !strings.Contains(ddl, "`tenant_id` integer NOT NULL,") {
			t.Fatalf("%s: tenant_id is not `integer NOT NULL` without a default:\n%s", table, ddl)
		}
		if !strings.Contains(ddl, "CONSTRAINT `"+tenantCheck(table)+"` CHECK (tenant_id > 0)") {
			t.Fatalf("%s: no CHECK (tenant_id > 0):\n%s", table, ddl)
		}
	}
	for name, want := range indexes {
		if !strings.Contains(schema[name], want) {
			t.Fatalf("index %s = %q, want columns %s", name, schema[name], want)
		}
	}
}

func (o ownedRebuild) assertDefaultTenant(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, table := range o.tables {
		var others int64
		if err := db.Raw(`SELECT COUNT(*) FROM ` + table + ` WHERE tenant_id IS NOT 1`).Scan(&others).Error; err != nil || others != 0 {
			t.Fatalf("%d rows of %s are outside the default tenant (%v)", others, table, err)
		}
	}
}

func (o ownedRebuild) assertSequences(t *testing.T, db *gorm.DB) {
	t.Helper()
	for table, want := range o.sequences {
		if got := sequenceOf(t, db, table); got != want {
			t.Fatalf("%s sequence = %d, want %d", table, got, want)
		}
	}
}

// testRebuild runs every check of ADR 0099's implementation step 3 on o.
func testRebuild(t *testing.T, o ownedRebuild) {
	t.Run("schema rows and re-open", func(t *testing.T) { testRebuildResult(t, o) })
	t.Run("rollback", func(t *testing.T) { testRebuildRollback(t, o) })
	t.Run("upgrade paths", func(t *testing.T) { testRebuildUpgrades(t, o) })
	t.Run("query plans", func(t *testing.T) { testRebuildPlans(t, o) })
}

func testRebuildResult(t *testing.T, o ownedRebuild) {
	m := migrationByName(t, o.name)
	if m.Version != o.version || LatestMigration(false) < m.Version {
		t.Fatalf("%s is migration %d, want %d at or before the head (%d)", o.name, m.Version, o.version, LatestMigration(false))
	}
	_, db := databaseThrough(t, m.Version-1)
	o.seed(t, db)
	before := o.readRows(t, db)
	if len(before) == 0 {
		t.Fatal("the seed wrote no row")
	}
	o.assertSequences(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if after := o.readRows(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed by the rebuild:\nbefore %v\nafter  %v", before, after)
	}
	o.assertTables(t, o.schema(t, db))
	o.assertDefaultTenant(t, db)
	o.assertSequences(t, db)
	var stale int64
	if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE name LIKE '%_before_tenants%'`).Scan(&stale).Error; err != nil || stale != 0 {
		t.Fatalf("renamed tables or their indexes left behind = %d (%v)", stale, err)
	}
	schema := o.schema(t, db)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(o.apply); err != nil {
		t.Fatalf("applying the step again: %v", err)
	}
	if got := o.schema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("a second run changed the schema:\n  %v\nwant\n  %v", got, schema)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("markers=%d err=%v", markers, err)
	}
	if got := o.readRows(t, db); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("rows after a second run = %v, want %v", got, before)
	}
}

func testRebuildRollback(t *testing.T, o ownedRebuild) {
	m := migrationByName(t, o.name)
	_, db := databaseThrough(t, m.Version-1)
	o.seed(t, db)
	rows, schema := o.readRows(t, db), o.schema(t, db)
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
	for _, table := range o.tables {
		if db.Migrator().HasColumn(table, "tenant_id") {
			t.Fatalf("%s.tenant_id survived the rollback", table)
		}
	}
	if got := o.schema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("tables after the rollback\n  %v\nwant\n  %v", got, schema)
	}
	if got := o.readRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the rollback = %v, want %v", got, rows)
	}
	o.assertSequences(t, db)
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("markers=%d err=%v, want 0", markers, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	o.assertTables(t, o.schema(t, db))
	if got := o.readRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the retry = %v, want %v", got, rows)
	}
}

func testRebuildUpgrades(t *testing.T, o ownedRebuild) {
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	want := o.schema(t, fresh.DB())
	o.assertHeadTables(t, want)

	paths := map[string]func(*testing.T) string{}
	if o.legacy != nil {
		paths["legacy v1"] = o.legacy
	}
	for _, v := range append(append([]int(nil), o.rewritten...), o.version) {
		if v <= 1 {
			continue // before the baseline there are no tables: the legacy path
		}
		paths[fmt.Sprintf("before %d", v)] = func(t *testing.T) string {
			path, db := databaseThrough(t, v-1)
			o.seed(t, db)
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
			if got := o.schema(t, db); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("upgraded schema\n  %v\nnew schema\n  %v", got, want)
			}
			o.assertDefaultTenant(t, db)
		})
	}
}

func testRebuildPlans(t *testing.T, o ownedRebuild) {
	st, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, c := range o.plans {
		plan := queryPlan(t, st.DB(), c.query, c.args)
		if !strings.Contains(plan, c.index) || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("%s: plan %q, want %s and no sort", c.query, plan, c.index)
		}
		for _, table := range o.tables {
			if strings.Contains(plan, "SCAN "+table+" ") || strings.HasSuffix(plan, "SCAN "+table) {
				t.Fatalf("%s: plan %q scans %s", c.query, plan, table)
			}
		}
	}
}

// execAll runs each statement on db.
func execAll(t *testing.T, db *gorm.DB, stmts ...string) {
	t.Helper()
	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}
