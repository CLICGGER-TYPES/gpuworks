package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/version"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestMeteringFacts|TestTheMeteringMarker|TestMeteringPages' ./internal/server/store/

// meteringTables are the tables migration 324 creates or changes.
var meteringTables = []string{"card_time_hourly", "card_time_daily", "metering_periods", "metering_writers", "usage_rolled_days", "usage_hourly", "usage_daily"}

// meteringMigration is migration 324 with its step run at now, so the
// anchor it writes is known.
func meteringMigration(t *testing.T, now time.Time) migration {
	t.Helper()
	m := migrationByName(t, "metering_facts")
	if m.Version != 324 || LatestMigration(false) < m.Version {
		t.Fatalf("metering_facts is migration %d, want 324 at or before the head (%d)", m.Version, LatestMigration(false))
	}
	m.Apply = func(tx *gorm.DB) error { return addMeteringFactsAt(tx, now) }
	return m
}

// meteringDatabase is a database through the migration before 324 with a
// usage hour, a usage day and a rolled day in it.
func meteringDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	_, db := databaseThrough(t, 323)
	execAll(t, db,
		`INSERT INTO usage_hourly (hour_ms, tenant_id, api_key_id, user_id, deployment_id, source, requests, prompt_tokens) VALUES (1765242000000, 1, 3, 1, 17, 0, 4, 400)`,
		`INSERT INTO usage_daily (day, tenant_id, api_key_id, user_id, deployment_id, source, requests, prompt_tokens) VALUES (20261208, 1, 3, 1, 17, 0, 9, 900)`,
		`INSERT INTO usage_rolled_days (day) VALUES (20261208)`)
	return db
}

func meteringRows(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'h|' || hour_ms || '|' || tenant_id || '|' || api_key_id || '|' || requests || '|' || prompt_tokens FROM usage_hourly ORDER BY hour_ms`,
		`SELECT 'd|' || day || '|' || tenant_id || '|' || api_key_id || '|' || requests || '|' || prompt_tokens FROM usage_daily ORDER BY day`,
		`SELECT 'r|' || day FROM usage_rolled_days ORDER BY day`,
	} {
		var rows []string
		if err := db.Raw(q).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		out = append(out, rows...)
	}
	return out
}

// meteringSchema is the exact SQL of the tables migration 324 touches and
// of their indexes, by name.
func meteringSchema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct{ Name, SQL string }
	in := "'" + strings.Join(meteringTables, "','") + "'"
	if err := db.Raw(`SELECT name, sql FROM sqlite_schema WHERE tbl_name IN (` + in + `) AND sql IS NOT NULL ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

func meteringMarkers(t *testing.T, db *gorm.DB) []PluginMarker {
	t.Helper()
	var out []PluginMarker
	if err := db.Where("name = ?", MeteringMarker).Find(&out).Error; err != nil {
		t.Fatal(err)
	}
	return out
}

func meteringPeriods(t *testing.T, db *gorm.DB) []MeteringPeriod {
	t.Helper()
	var out []MeteringPeriod
	if err := db.Order("hour_ms").Find(&out).Error; err != nil {
		t.Fatal(err)
	}
	return out
}

// assertMeteringSchema checks the tables and indexes migration 324 leaves.
func assertMeteringSchema(t *testing.T, schema map[string]string) {
	t.Helper()
	for _, c := range []struct{ name, want string }{
		{"card_time_hourly", "PRIMARY KEY (`hour_ms`,`tenant_id`,`owner_account_id`,`deployment_id`,`gpu_model`)"},
		{"card_time_daily", "PRIMARY KEY (`day`,`tenant_id`,`owner_account_id`,`deployment_id`,`gpu_model`)"},
		{"idx_card_time_hourly_tenant_page", "(`tenant_id`,`hour_ms`,`owner_account_id`,`deployment_id`,`gpu_model`)"},
		{"idx_card_time_daily_tenant_page", "(`tenant_id`,`day`,`owner_account_id`,`deployment_id`,`gpu_model`)"},
		{"idx_usage_hourly_tenant_page", "(`tenant_id`,`hour_ms`,`api_key_id`,`user_id`,`deployment_id`,`source`)"},
		{"idx_usage_daily_tenant_page", "(`tenant_id`,`day`,`api_key_id`,`user_id`,`deployment_id`,`source`)"},
		{"metering_periods", "`dropped_rows` integer NOT NULL DEFAULT 0"},
		{"metering_periods", "`started_minute_ms` integer NOT NULL DEFAULT 0"},
		{"metering_periods", "`finished_minute_ms` integer NOT NULL DEFAULT 0"},
		{"metering_periods", "`partial_samples` integer NOT NULL DEFAULT 0"},
		{"card_time_hourly", "`last_minute_ms` integer NOT NULL DEFAULT 0"},
		{"idx_metering_periods_dropped", "(`dropped_rows`) WHERE dropped_rows > 0"},
		{"metering_writers", "`last_flush_ms` integer NOT NULL"},
		{"usage_rolled_days", "`card_samples` integer"},
		{"usage_rolled_days", "`partial_samples` integer"},
	} {
		if !strings.Contains(schema[c.name], c.want) {
			t.Fatalf("%s = %q, want %s", c.name, schema[c.name], c.want)
		}
	}
	for _, table := range []string{"card_time_hourly", "card_time_daily"} {
		ddl := schema[table]
		if !strings.Contains(ddl, "`tenant_id` integer NOT NULL,") || !strings.Contains(ddl, "CONSTRAINT `"+tenantCheck(table)+"` CHECK (tenant_id > 0)") {
			t.Fatalf("%s: tenant_id is not NOT NULL with CHECK (tenant_id > 0) and no default:\n%s", table, ddl)
		}
	}
	for _, gone := range []string{legacyUsageHourlyTenantIndex, legacyUsageDailyTenantIndex} {
		if sql, ok := schema[gone]; ok {
			t.Fatalf("index %s survived: %s", gone, sql)
		}
	}
}

// The migration creates the card time, period and writer tables, writes
// the anchor (an open period for the first whole hour after it ran),
// gives usage_rolled_days its card_samples and partial_samples (nil on the
// days rolled before),
// widens the per-tenant usage indexes and writes the metering marker,
// changing no row; running it again changes nothing.
func TestMeteringFactsMigrationCreatesTheTablesTheAnchorAndTheMarker(t *testing.T) {
	db := meteringDatabase(t)
	before := meteringRows(t, db)
	ran := time.Date(2026, 12, 9, 10, 42, 7, 0, time.UTC)
	m := meteringMigration(t, ran)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if after := meteringRows(t, db); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("rows changed by the migration:\nbefore %v\nafter  %v", before, after)
	}
	assertMeteringSchema(t, meteringSchema(t, db))
	anchor := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC).UnixMilli()
	if got := meteringPeriods(t, db); len(got) != 1 || got[0].HourMS != anchor || got[0].CardSamples != 0 || got[0].ClosedAtMS != nil {
		t.Fatalf("periods = %+v, want one open period at %d", got, anchor)
	}
	var unset, days int64
	if err := db.Raw(`SELECT COUNT(*) FILTER (WHERE card_samples IS NULL AND partial_samples IS NULL), COUNT(*) FROM usage_rolled_days`).Row().Scan(&unset, &days); err != nil || days != 1 || unset != 1 {
		t.Fatalf("days rolled before = %d, %d without card_samples and partial_samples (%v), want 1 and 1", days, unset, err)
	}
	var writers int64
	if err := db.Model(&MeteringWriter{}).Count(&writers).Error; err != nil || writers != 0 {
		t.Fatalf("writers = %d (%v), want none", writers, err)
	}
	if got := meteringMarkers(t, db); len(got) != 1 || got[0].Version != MeteringMarkerVersion || got[0].WrittenBy != version.Version || got[0].UpdatedAt.IsZero() {
		t.Fatalf("metering marker = %+v, want version %d by %s", got, MeteringMarkerVersion, version.Version)
	}

	schema := meteringSchema(t, db)
	if err := migrateDB(db, []migration{meteringMigration(t, ran.Add(3*time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return addMeteringFactsAt(tx, ran.Add(5*time.Hour)) }); err != nil {
		t.Fatalf("applying the step again: %v", err)
	}
	if got := meteringSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("a second run changed the schema:\n  %v\nwant\n  %v", got, schema)
	}
	if got := meteringPeriods(t, db); len(got) != 1 || got[0].HourMS != anchor {
		t.Fatalf("periods after a second run = %+v, want the first anchor only", got)
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&records).Error; err != nil || records != 1 {
		t.Fatalf("migration records=%d err=%v", records, err)
	}
	if got := meteringMarkers(t, db); len(got) != 1 {
		t.Fatalf("metering markers after a second run = %+v, want one", got)
	}
}

// The anchor of the migration as it ships is the first whole UTC hour after
// it ran: never the hour it ran in, never one further.
func TestMeteringFactsMigrationAnchorsTheNextWholeHour(t *testing.T) {
	_, db := databaseThrough(t, 323)
	before := time.Now().UTC()
	if err := migrateDB(db, []migration{migrationByName(t, "metering_facts")}); err != nil {
		t.Fatal(err)
	}
	after := time.Now().UTC()
	got := meteringPeriods(t, db)
	low, high := before.Truncate(time.Hour).Add(time.Hour).UnixMilli(), after.Truncate(time.Hour).Add(time.Hour).UnixMilli()
	if len(got) != 1 || got[0].HourMS < low || got[0].HourMS > high || got[0].HourMS%time.Hour.Milliseconds() != 0 {
		t.Fatalf("periods = %+v, want one whole hour in [%d, %d]", got, low, high)
	}
}

// The step never lowers a metering marker a later step raised, and keeps
// the build that raised it named.
func TestMeteringFactsMigrationKeepsAHigherMarker(t *testing.T) {
	db := meteringDatabase(t)
	if err := db.Create(&PluginMarker{Name: MeteringMarker, Version: 2, WrittenBy: "v27.6.0", UpdatedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return addMeteringFactsAt(tx, time.Now().UTC()) }); err != nil {
		t.Fatal(err)
	}
	if got := meteringMarkers(t, db); len(got) != 1 || got[0].Version != 2 || got[0].WrittenBy != "v27.6.0" {
		t.Fatalf("metering marker = %+v, want version 2 by v27.6.0 kept", got)
	}
}

// A failure after the step ran rolls back the tables, the anchor, the
// column, the index change, the migration record and the marker together:
// the next start repeats the whole step.
func TestMeteringFactsMigrationRollsBackItsStepRecordAndMarker(t *testing.T) {
	db := meteringDatabase(t)
	rows, schema := meteringRows(t, db), meteringSchema(t, db)
	ran := time.Date(2026, 12, 9, 10, 42, 7, 0, time.UTC)
	m := meteringMigration(t, ran)
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		if !tx.Migrator().HasTable("metering_periods") || len(meteringMarkers(t, tx)) != 1 {
			return fmt.Errorf("the step did not run before the injected failure")
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	for _, table := range []string{"card_time_hourly", "card_time_daily", "metering_periods", "metering_writers"} {
		if db.Migrator().HasTable(table) {
			t.Fatalf("%s survived the rollback", table)
		}
	}
	if got := meteringSchema(t, db); fmt.Sprint(got) != fmt.Sprint(schema) {
		t.Fatalf("tables after the rollback\n  %v\nwant\n  %v", got, schema)
	}
	if got := meteringRows(t, db); fmt.Sprint(got) != fmt.Sprint(rows) {
		t.Fatalf("rows after the rollback = %v, want %v", got, rows)
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&records).Error; err != nil || records != 0 {
		t.Fatalf("migration records=%d err=%v, want 0", records, err)
	}
	if got := meteringMarkers(t, db); len(got) != 0 {
		t.Fatalf("metering marker survived the rollback: %+v", got)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	assertMeteringSchema(t, meteringSchema(t, db))
	if got := meteringPeriods(t, db); len(got) != 1 {
		t.Fatalf("periods after the retry = %+v, want the anchor", got)
	}
}

// A database upgraded from the release before migration 324 has exactly the
// tables and indexes of a new one.
func TestMeteringFactsUpgradedAndNewDatabasesHaveTheSameTables(t *testing.T) {
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	want := meteringSchema(t, fresh.DB())
	assertMeteringSchema(t, want)

	path, db := databaseThrough(t, 323)
	closeGorm(t, db)
	upgraded, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	if got := meteringSchema(t, upgraded.DB()); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("upgraded schema\n  %v\nnew schema\n  %v", got, want)
	}
}

// The marker the store writes is the one this build reads, at the same
// version, and a database with it starts; one at the next version refuses
// to start (ADR 0103 decision 7).
func TestTheMeteringMarkerIsOneThisBuildReads(t *testing.T) {
	if got, ok := compat.CoreMarkers()[MeteringMarker]; !ok || got != MeteringMarkerVersion {
		t.Fatalf("compat reads %s at %d (listed %v), the store writes %d", MeteringMarker, got, ok, MeteringMarkerVersion)
	}
	stored := []extapi.Marker{{Name: MeteringMarker, Version: MeteringMarkerVersion, WrittenBy: "v26.12.1"}}
	if err := compat.CheckStartup(stored, false); err != nil {
		t.Fatalf("this build refuses its own metering marker: %v", err)
	}
	newer := []extapi.Marker{{Name: MeteringMarker, Version: MeteringMarkerVersion + 1, WrittenBy: "v27.6.0"}}
	if err := compat.CheckStartup(newer, false); err == nil {
		t.Fatal("a newer metering marker did not refuse the start")
	}
}

// The pages of ADR 0103 decision 4 read one tenant's rows in the order of
// the rest of the primary key through the widened indexes, and every
// tenant's in primary key order, with neither a scan nor a sort.
func TestMeteringPagesReadInIndexOrder(t *testing.T) {
	st := newTestStore(t)
	for _, c := range []struct {
		query, index string
		args         []any
	}{
		{`SELECT * FROM usage_hourly WHERE tenant_id = ? AND hour_ms >= ? AND hour_ms < ? AND (hour_ms, api_key_id, user_id, deployment_id, source) > (?, ?, ?, ?, ?) ORDER BY hour_ms, api_key_id, user_id, deployment_id, source LIMIT 500`,
			usageHourlyTenantPageIndex, []any{1, 0, 1, 0, 0, 0, 0, 0}},
		{`SELECT * FROM usage_daily WHERE tenant_id = ? AND day >= ? AND day < ? ORDER BY day, api_key_id, user_id, deployment_id, source LIMIT 500`,
			usageDailyTenantPageIndex, []any{1, 0, 1}},
		{`SELECT * FROM card_time_hourly WHERE tenant_id = ? AND hour_ms >= ? AND hour_ms < ? AND (hour_ms, owner_account_id, deployment_id, gpu_model) > (?, ?, ?, ?) ORDER BY hour_ms, owner_account_id, deployment_id, gpu_model LIMIT 500`,
			"idx_card_time_hourly_tenant_page", []any{1, 0, 1, 0, 0, 0, ""}},
		{`SELECT * FROM card_time_daily WHERE tenant_id = ? AND day >= ? AND day < ? ORDER BY day, owner_account_id, deployment_id, gpu_model LIMIT 500`,
			"idx_card_time_daily_tenant_page", []any{1, 0, 1}},
		{`SELECT * FROM usage_hourly WHERE hour_ms >= ? AND hour_ms < ? ORDER BY hour_ms, tenant_id, api_key_id, user_id, deployment_id, source LIMIT 500`,
			"sqlite_autoindex_usage_hourly_1", []any{0, 1}},
		{`SELECT * FROM card_time_hourly WHERE hour_ms >= ? AND hour_ms < ? ORDER BY hour_ms, tenant_id, owner_account_id, deployment_id, gpu_model LIMIT 500`,
			"sqlite_autoindex_card_time_hourly_1", []any{0, 1}},
		{`SELECT hour_ms FROM metering_periods WHERE closed_at_ms IS NOT NULL ORDER BY hour_ms DESC LIMIT 1`,
			"", nil},
		{droppedRowsQuery, "COVERING INDEX idx_metering_periods_dropped", nil},
	} {
		plan := queryPlan(t, st.DB(), c.query, c.args)
		if !strings.Contains(plan, c.index) || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("%s: plan %q, want %s and no sort", c.query, plan, c.index)
		}
	}
}
