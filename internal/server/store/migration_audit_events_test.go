package store

import (
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/version"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'Audit' ./internal/server/store/

// newAuditStore is newTestStore for a build that keeps audit events.
func newAuditStore(t *testing.T) *Store {
	t.Helper()
	return openAuditStore(t, memdb.DSN(t, "audit"))
}

func openAuditStore(t *testing.T, dsn string) *Store {
	t.Helper()
	s, err := OpenWith(dsn, bus.New(), OpenOptions{Audit: true})
	if err != nil {
		t.Fatalf("open with audit events: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// auditSchema is the SQL of audit_events and of its indexes, by name.
func auditSchema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct{ Name, SQL string }
	if err := db.Raw(`SELECT name, sql FROM sqlite_schema WHERE tbl_name = 'audit_events'`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

func auditMarkers(t *testing.T, db *gorm.DB) []PluginMarker {
	t.Helper()
	var out []PluginMarker
	if err := db.Where("name = ?", "audit").Find(&out).Error; err != nil {
		t.Fatal(err)
	}
	return out
}

// tableNames are the tables of db, SQLite's own left out.
func tableNames(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var out []string
	if err := db.Raw(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`).Scan(&out).Error; err != nil {
		t.Fatal(err)
	}
	return out
}

// Without the switch there is no table, no marker and no migration, and the
// schema version is the one of the steps every build has.
func TestAStoreWithoutAuditHasNoneOfIt(t *testing.T) {
	for name, dsn := range map[string]string{"in memory": memdb.DSN(t, ""), "file": filepath.Join(t.TempDir(), "gpuworks.db")} {
		t.Run(name, func(t *testing.T) {
			s, err := Open(dsn, bus.New())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if got := auditSchema(t, s.db); len(got) != 0 {
				t.Errorf("audit objects without audit: %v", got)
			}
			if got := auditMarkers(t, s.db); len(got) != 0 {
				t.Errorf("audit marker without audit: %+v", got)
			}
			var steps int64
			if err := s.db.Model(&SchemaMigration{}).Where("version = 340 OR name = 'audit_events'").Count(&steps).Error; err != nil || steps != 0 {
				t.Errorf("audit migrations recorded = %d, %v", steps, err)
			}
			if got, err := s.CurrentMigration(); err != nil || got != LatestMigration(false) {
				t.Errorf("schema version = %d, %v; want %d", got, err, LatestMigration(false))
			}
		})
	}
	for _, m := range coreMigrations(false) {
		if m.Name == "audit_events" {
			t.Error("a build without audit events has the migration")
		}
	}
	if !slices.ContainsFunc(coreMigrations(true), func(m migration) bool { return m.Version == 340 && m.Name == "audit_events" }) {
		t.Error("a build with audit events lacks the migration")
	}
}

func TestAuditEventsMigrationMakesTheTableTheIndexesAndTheMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	s := openAuditStore(t, path)
	var columns []struct {
		Name    string
		Type    string
		NotNull int `gorm:"column:notnull"`
		Pk      int
		Dflt    *string `gorm:"column:dflt_value"`
	}
	if err := s.db.Raw(`SELECT name, type, "notnull", pk, dflt_value FROM pragma_table_info('audit_events') ORDER BY cid`).Scan(&columns).Error; err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range columns {
		// SQLite reports the standard type names in upper case.
		text := c.Name + " " + strings.ToLower(c.Type)
		if c.NotNull == 1 {
			text += " not null"
		}
		if c.Pk == 1 {
			text += " key"
		}
		if c.Dflt != nil {
			text += " default " + *c.Dflt
		}
		got = append(got, text)
	}
	want := []string{
		"id integer key", "at integer not null", "tenant_id integer not null",
		"actor_kind text not null", "actor_user_id integer", "actor_name text not null", "on_behalf_of text",
		"action text not null", "object_kind text", "object_id text", "object_name text",
		"result text not null", "code text", "retention_days_before integer", "retention_days_after integer",
		"request_id text", "client_addr text", "peer_addr text", "credential_ref text",
		"anchor_hash blob", "hash_version integer not null", "prev_hash blob not null", "hash blob not null",
	}
	if !slices.Equal(got, want) {
		t.Errorf("columns\n  %v\nwant\n  %v", got, want)
	}

	schema := auditSchema(t, s.db)
	indexes := map[string]string{
		"idx_audit_events_tenant_at":        "(`tenant_id`,`at`)",
		"idx_audit_events_at":               "(`at`)",
		"idx_audit_events_actor_at":         "(`actor_user_id`,`at`)",
		"idx_audit_events_tenant_action_at": "(`tenant_id`,`action`,`at`)",
		"idx_audit_events_tenant_object_at": "(`tenant_id`,`object_kind`,`object_id`,`at`)",
		"idx_audit_events_client_at":        "(`client_addr`,`at`)",
		"idx_audit_events_credential_at":    "(`credential_ref`,`at`)",
		"idx_audit_events_tenant_result_at": "(`tenant_id`,`result`,`at`) WHERE result <> 'ok'",
		"idx_audit_events_result_at":        "(`result`,`at`) WHERE result <> 'ok'",
	}
	for name, on := range indexes {
		if want := "CREATE INDEX `" + name + "` ON `audit_events`" + on; schema[name] != want {
			t.Errorf("index %s = %q, want %q", name, schema[name], want)
		}
	}
	if len(schema) != len(indexes)+1 {
		t.Errorf("objects of audit_events = %v, want the table and its nine indexes", slices.Sorted(maps.Keys(schema)))
	}
	if ddl := schema["audit_events"]; strings.Contains(ddl, "AUTOINCREMENT") || strings.Contains(ddl, "REFERENCES") {
		t.Errorf("the table counts ids itself or has a foreign key: %s", ddl)
	}
	marks := auditMarkers(t, s.db)
	if len(marks) != 1 || marks[0].Version != 1 || marks[0].WrittenBy != version.Version {
		t.Fatalf("audit marker = %+v, want version 1 by %s", marks, version.Version)
	}

	// Opening again, and running the step again, change nothing.
	if err := uncheckedDB(s.db).Transaction(addAuditEvents); err != nil {
		t.Fatalf("the step again: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	again := openAuditStore(t, path)
	if got := auditSchema(t, again.db); !maps.Equal(got, schema) {
		t.Errorf("a second open changed the schema:\n%v\nwant\n%v", got, schema)
	}
	if got := auditMarkers(t, again.db); !reflect.DeepEqual(got, marks) {
		t.Errorf("a second open changed the marker: %+v, want %+v", got, marks)
	}
	// The in-memory record of the schema is the same.
	if got := auditSchema(t, newAuditStore(t).db); !maps.Equal(got, schema) {
		t.Errorf("the in-memory schema differs:\n%v\nwant\n%v", got, schema)
	}
}

// A failure after the step ran takes back the table, the record and the
// marker together, and the next start repeats the step.
func TestAuditEventsMigrationRollsBackWhole(t *testing.T) {
	_, db := databaseThrough(t, LatestMigration(false))
	step := migrationByName(t, "audit_events")
	if step.Version != 340 || !step.Audit {
		t.Fatalf("audit_events = migration %d, audit %v", step.Version, step.Audit)
	}
	failing := step
	failing.Apply = func(tx *gorm.DB) error {
		if err := step.Apply(tx); err != nil {
			return err
		}
		if len(auditSchema(t, tx)) != 10 || len(auditMarkers(t, tx)) != 1 {
			t.Error("the step did not run before the injected failure")
		}
		return errors.New("injected failure")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = 340").Count(&records).Error; err != nil {
		t.Fatal(err)
	}
	if left := auditSchema(t, db); len(left) != 0 || len(auditMarkers(t, db)) != 0 || records != 0 {
		t.Fatalf("after the rollback: objects %v, markers %v, records %d", left, auditMarkers(t, db), records)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if len(auditSchema(t, db)) != 10 || len(auditMarkers(t, db)) != 1 {
		t.Fatal("the retry did not make the table and the marker")
	}
}

// A database that has run without audit events gets them from the first open
// with the switch, and keeps its rows.
func TestAuditIsEnabledOnADatabaseThatRanWithoutIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	s, err := Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateNodePending("kept"); err != nil {
		t.Fatal(err)
	}
	before := tableNames(t, s.db)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	enabled := openAuditStore(t, path)
	if marks := auditMarkers(t, enabled.db); len(marks) != 1 {
		t.Errorf("audit markers = %+v, want one", marks)
	}
	want := append(slices.Clone(before), "audit_events")
	slices.Sort(want)
	if got := tableNames(t, enabled.db); !slices.Equal(got, want) {
		t.Errorf("tables = %v, want the earlier ones and audit_events", got)
	}
	var names []string
	if err := enabled.db.Raw("SELECT name FROM nodes").Scan(&names).Error; err != nil || !slices.Equal(names, []string{"kept"}) {
		t.Errorf("nodes = %v, %v", names, err)
	}
	if err := enabled.CheckCurrentSchema(t.Context()); err != nil {
		t.Errorf("the schema with audit events is not current: %v", err)
	}
}

// auditRow is a row every check accepts, with changes over it.
func auditRow(changes map[string]any) map[string]any {
	hash := func(b byte) []byte { return []byte(strings.Repeat(string(b), 32)) }
	row := map[string]any{
		"id": 1, "at": 1766534400000, "tenant_id": 1, "actor_kind": "session", "actor_name": "ann",
		"action": "deployments.delete", "result": "ok", "hash_version": 1, "prev_hash": hash('a'), "hash": hash('b'),
	}
	maps.Copy(row, changes)
	return row
}

func insertAuditRow(db *gorm.DB, row map[string]any) error {
	columns := slices.Sorted(maps.Keys(row))
	values := make([]any, len(columns))
	for i, c := range columns {
		values[i] = row[c]
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",")
	return db.Exec("INSERT INTO audit_events ("+strings.Join(columns, ",")+") VALUES ("+marks+")", values...).Error
}

// The table refuses each row the rules exclude, for the rule meant, and takes
// the rows at their limits.
func TestAuditEventsChecks(t *testing.T) {
	db := newAuditStore(t).db
	short := []byte("short")
	hash := []byte(strings.Repeat("h", 32))
	accepted := map[string]map[string]any{
		"plain":              nil,
		"a user":             {"actor_user_id": 3},
		"a refusal":          {"result": "refused", "code": "FORBIDDEN"},
		"a failure":          {"result": "failed", "code": "INTERNAL_ERROR"},
		"a retention change": {"action": auditlog.ActionRetentionSet, "retention_days_before": 30, "retention_days_after": 90},
		"a first retention":  {"action": auditlog.ActionRetentionSet, "retention_days_after": 90},
		"a cut":              {"action": auditlog.ActionTrim, "anchor_hash": hash},
		"a cut by size":      {"action": auditlog.ActionTrimSize, "anchor_hash": hash},
	}
	for _, kind := range []string{auditlog.ActorSession, auditlog.ActorPlatformToken, auditlog.ActorAPIKey, auditlog.ActorSystem, auditlog.ActorExtension, auditlog.ActorEnrollmentToken, auditlog.ActorClusterMember} {
		accepted["actor "+kind] = map[string]any{"actor_kind": kind}
	}
	refused := map[string]struct {
		check string
		row   map[string]any
	}{
		"id zero":                        {"id", map[string]any{"id": 0}},
		"id negative":                    {"id", map[string]any{"id": -1}},
		"no tenant":                      {"tenant_id", map[string]any{"tenant_id": 0}},
		"unknown actor":                  {"actor_kind", map[string]any{"actor_kind": "robot"}},
		"a user for the system":          {"actor_user", map[string]any{"actor_kind": "system", "actor_user_id": 3}},
		"a user for an extension":        {"actor_user", map[string]any{"actor_kind": "extension", "actor_user_id": 3}},
		"unknown result":                 {"result", map[string]any{"result": "maybe", "code": "X"}},
		"ok with a code":                 {"code", map[string]any{"code": "X"}},
		"refused without a code":         {"code", map[string]any{"result": "refused"}},
		"a cut without its hash":         {"anchor", map[string]any{"action": auditlog.ActionTrim}},
		"a cut by size without its hash": {"anchor", map[string]any{"action": auditlog.ActionTrimSize}},
		"an anchor hash elsewhere":       {"anchor", map[string]any{"anchor_hash": hash}},
		"retention days elsewhere":       {"retention", map[string]any{"retention_days_after": 90}},
		"retention days refused":         {"retention", map[string]any{"action": auditlog.ActionRetentionSet, "result": "refused", "code": "X", "retention_days_before": 30}},
		"hash version zero":              {"hashes", map[string]any{"hash_version": 0}},
		"short previous hash":            {"hashes", map[string]any{"prev_hash": short}},
		"short hash":                     {"hashes", map[string]any{"hash": short}},
		"short anchor hash":              {"hashes", map[string]any{"action": auditlog.ActionTrim, "anchor_hash": short}},
	}
	// The limits count bytes: each character here is three.
	for column, limit := range map[string]int{
		"actor_name": auditlog.MaxActorName, "on_behalf_of": auditlog.MaxOnBehalfOf, "action": auditlog.MaxAction,
		"object_kind": auditlog.MaxObjectKind, "object_id": auditlog.MaxObjectID, "object_name": auditlog.MaxObjectName,
		"code": auditlog.MaxCode, "request_id": auditlog.MaxRequestID, "client_addr": auditlog.MaxAddr,
		"peer_addr": auditlog.MaxAddr, "credential_ref": auditlog.MaxCredentialRef,
	} {
		text := strings.Repeat("审", limit/3) + strings.Repeat("x", limit%3)
		long, over := map[string]any{column: text}, map[string]any{column: text + "x"}
		if column == "code" {
			long["result"], over["result"] = "failed", "failed"
		}
		accepted[column+" at its limit"] = long
		refused[column+" over its limit"] = struct {
			check string
			row   map[string]any
		}{"text", over}
	}
	id := 0
	for name, changes := range accepted {
		id++
		row := auditRow(changes)
		row["id"] = id
		if err := insertAuditRow(db, row); err != nil {
			t.Errorf("%s is refused: %v", name, err)
		}
	}
	for name, c := range refused {
		row := auditRow(c.row)
		if _, set := c.row["id"]; !set {
			id++
			row["id"] = id
		}
		if err := insertAuditRow(db, row); err == nil || !strings.Contains(err.Error(), "chk_audit_events_"+c.check) {
			t.Errorf("%s: %v, want chk_audit_events_%s to refuse it", name, err, c.check)
		}
	}
	for _, column := range []string{"at", "tenant_id", "actor_kind", "actor_name", "action", "result", "hash_version", "prev_hash", "hash"} {
		id++
		if err := insertAuditRow(db, auditRow(map[string]any{"id": id, column: nil})); err == nil {
			t.Errorf("a row without %s is accepted", column)
		}
	}
}

// The entity reads and writes every column of the table, and no other.
func TestAuditEventMatchesItsTable(t *testing.T) {
	db := newAuditStore(t).db
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(&AuditEvent{}); err != nil {
		t.Fatal(err)
	}
	var columns []string
	if err := db.Raw(`SELECT name FROM pragma_table_info('audit_events')`).Scan(&columns).Error; err != nil {
		t.Fatal(err)
	}
	fields := slices.Clone(stmt.Schema.DBNames)
	slices.Sort(fields)
	slices.Sort(columns)
	if stmt.Schema.Table != "audit_events" || !slices.Equal(fields, columns) {
		t.Errorf("%s fields %v, columns %v", stmt.Schema.Table, fields, columns)
	}
}

func TestTheAuditMarkerIsOneThisBuildReads(t *testing.T) {
	if got, ok := compat.CoreMarkers()[AuditMarker]; !ok || got != AuditMarkerVersion {
		t.Fatalf("compat reads %s at %d (listed %v), the store writes %d", AuditMarker, got, ok, AuditMarkerVersion)
	}
	markers, err := newAuditStore(t).PluginMarkers()
	if err != nil {
		t.Fatal(err)
	}
	if err := compat.CheckStartup(markers, true); err != nil {
		t.Fatalf("a build with audit events refuses its own database: %v", err)
	}
	if err := compat.CheckStartup(markers, false); refusalCode(err) != "AUDIT_REQUIRED" {
		t.Fatalf("a build without audit events = %v, want AUDIT_REQUIRED", err)
	}
}
