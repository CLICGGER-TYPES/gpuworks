package store

import (
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func openBeforeSleepOrderGen(t *testing.T, name string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(memdb.DSN(t, name)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE instances (id INTEGER PRIMARY KEY, uuid TEXT, deployment_id INTEGER, state TEXT, sleep_level INTEGER)`,
		`INSERT INTO instances (id, uuid, deployment_id, state, sleep_level) VALUES (1, 'old-sleeper', 1, 'running', 1)`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// Migration 329 adds desired_sleep_gen and observed_sleep_gen to instances
// idempotently, defaults existing rows to 0, upgrades cleanly from schema 328,
// and rolls back cleanly on failure.
func TestMigration329InstanceSleepOrderGen(t *testing.T) {
	m := migrationByName(t, "instance_sleep_order_gen")
	if m.Version != 329 || LatestMigration(false) < m.Version {
		t.Fatalf("instance_sleep_order_gen is migration %d, want 329 at or before head (%d)", m.Version, LatestMigration(false))
	}

	db := openBeforeSleepOrderGen(t, "sleep-order-gen-329")
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"DesiredSleepGen", "ObservedSleepGen"} {
		if !db.Migrator().HasColumn(&Instance{}, col) {
			t.Fatalf("instances.%s missing after migration 329", col)
		}
	}
	var row struct {
		DesiredSleepGen  uint64
		ObservedSleepGen uint64
	}
	if err := db.Raw(`SELECT desired_sleep_gen, observed_sleep_gen FROM instances WHERE id = 1`).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.DesiredSleepGen != 0 || row.ObservedSleepGen != 0 {
		t.Fatalf("existing instance gens = %+v, want 0/0", row)
	}
	// Idempotent with and without marker.
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("rerun with marker: %v", err)
	}
	if err := db.Exec("DELETE FROM schema_migrations WHERE version = 329").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("rerun without marker: %v", err)
	}

	// Upgrade from a real schema-328 database applies migration 329 cleanly.
	_, upDB := databaseThrough(t, 328)
	if err := migrateDB(upDB, []migration{m}); err != nil {
		t.Fatalf("upgrade 328 -> 329: %v", err)
	}
	for _, col := range []string{"DesiredSleepGen", "ObservedSleepGen"} {
		if !upDB.Migrator().HasColumn(&Instance{}, col) {
			t.Fatalf("upgrade 328 -> 329: instances.%s missing", col)
		}
	}

	// Failure inside migration 329 leaves neither column nor marker.
	rollback := openBeforeSleepOrderGen(t, "sleep-order-gen-329-rollback")
	want := errors.New("injected sleep_order_gen failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, want) {
		t.Fatalf("failing migration error = %v, want %v", err, want)
	}
	for _, col := range []string{"DesiredSleepGen", "ObservedSleepGen"} {
		if rollback.Migrator().HasColumn(&Instance{}, col) {
			t.Fatalf("instances.%s survived failed migration 329", col)
		}
	}
	var count int64
	if err := rollback.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("marker count = %d err=%v, want 0", count, err)
	}
}
