package store

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// sharedMemoryDSN names a shared-cache memory database for this run of the
// test alone: a fixed name outlives the test while a connection stays open,
// so a second run (-count=2) would find the first run's tables.
func sharedMemoryDSN(t *testing.T, name string) string {
	return memdb.DSN(t, fmt.Sprintf("%s-%s-%x", t.Name(), name, rand.Uint64()))
}

// newRunStore is a store for this run of the test alone (sharedMemoryDSN).
func newRunStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(sharedMemoryDSN(t, "store"), bus.New())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return st
}

// Migration 256 creates data_steps. A database with no deployment stored
// with priority scheduling on (a fresh install among them) has nothing for
// the priority step to judge and records it done; one with such a row leaves
// it to the startup step. It is idempotent and rolls back whole.
func TestDataStepsMigration(t *testing.T) {
	open := func(name string, priorityOn bool) *gorm.DB {
		t.Helper()
		db, err := gorm.Open(sqlite.Open(sharedMemoryDSN(t, name)), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("CREATE TABLE deployments (id INTEGER PRIMARY KEY, name TEXT, priority_scheduling NUMERIC NOT NULL DEFAULT false)").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("INSERT INTO deployments (id, name, priority_scheduling) VALUES (1, 'a', ?)", priorityOn).Error; err != nil {
			t.Fatal(err)
		}
		return db
	}
	done := func(db *gorm.DB) bool {
		t.Helper()
		var n int64
		if err := db.Table("data_steps").Where("name = ?", DataStepPriorityScheduling).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	m := migrationByVersion(t, 256)
	for _, tc := range []struct {
		name       string
		priorityOn bool
		recorded   bool
	}{{"nothing stored on", false, true}, {"a row stored on", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			db := open(fmt.Sprintf("data-steps-%v", tc.priorityOn), tc.priorityOn)
			if err := migrateDB(db, []migration{m}); err != nil {
				t.Fatal(err)
			}
			if !db.Migrator().HasTable(&DataStep{}) || !db.Migrator().HasColumn(&DataStep{}, "DoneAt") {
				t.Fatal("data_steps was not created")
			}
			if done(db) != tc.recorded {
				t.Fatalf("priority step recorded = %v, want %v", done(db), tc.recorded)
			}
			var marker SchemaMigration
			if err := db.First(&marker, 256).Error; err != nil || marker.Name != "data_steps" {
				t.Fatalf("marker = %+v err=%v", marker, err)
			}
			if err := migrateDB(db, []migration{m}); err != nil {
				t.Fatalf("not idempotent: %v", err)
			}
			if err := db.Exec("DELETE FROM schema_migrations WHERE version = 256").Error; err != nil {
				t.Fatal(err)
			}
			if err := migrateDB(db, []migration{m}); err != nil {
				t.Fatalf("rerun without the marker: %v", err)
			}
			if done(db) != tc.recorded {
				t.Fatalf("rerun recorded = %v, want %v", done(db), tc.recorded)
			}
		})
	}
	// A database without a deployments table (an upgrade path that starts
	// from a partial schema) has nothing stored on either.
	bare, err := gorm.Open(sqlite.Open(sharedMemoryDSN(t, "data-steps-bare")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(bare, []migration{m}); err != nil || !done(bare) {
		t.Fatalf("no deployments table: err=%v done=%v", err, done(bare))
	}

	rollback := open("data-steps-rollback", false)
	want := errors.New("injected data_steps failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, want) {
		t.Fatalf("error = %v", err)
	}
	if rollback.Migrator().HasTable(&DataStep{}) {
		t.Fatal("a failed migration left data_steps")
	}
	var markers int64
	if err := rollback.Model(&SchemaMigration{}).Where("version = 256").Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("a failed migration left its marker (%d, %v)", markers, err)
	}
	if err := migrateDB(rollback, []migration{m}); err != nil || !done(rollback) {
		t.Fatalf("the next start: err=%v done=%v", err, done(rollback))
	}
}

// A fresh database has the priority step recorded without running it.
func TestAFreshStoreHasThePriorityStepDone(t *testing.T) {
	st := newRunStore(t)
	if ok, err := st.DataStepDone(DataStepPriorityScheduling); err != nil || !ok {
		t.Fatalf("done = %v err=%v", ok, err)
	}
	if ok, err := st.DataStepDone("never-run"); err != nil || ok {
		t.Fatalf("an unknown step = %v err=%v", ok, err)
	}
}

// The step's writes and its record are one transaction: an error in the
// middle leaves the rows, their events and the record as they were, and the
// next start does the work.
func TestThePriorityStepRollsBackWholeAndIsRedone(t *testing.T) {
	st := newRunStore(t)
	if err := st.db.Where("name = ?", DataStepPriorityScheduling).Delete(&DataStep{}).Error; err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{Name: "p", ServedName: "p", PriorityScheduling: true})
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[uint]PriorityOffReason{dep.ID: {Code: "PRIORITY_SCHEDULING_TARGET_UNVERIFIED"}}
	want := errors.New("injected")
	_, err = st.runDataStep(DataStepPriorityScheduling, func(tx *gorm.DB) error {
		if _, _, err := turnOffPriorityScheduling(tx, reasons); err != nil {
			return err
		}
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("err = %v", err)
	}
	if row, _ := st.GetDeployment(dep.ID); !row.PriorityScheduling {
		t.Fatal("a failed step turned the switch off")
	}
	if events, _ := st.DeploymentEventsByCode(dep.ID, []string{EventDeploymentPrioritySchedulingOff}, 10); len(events) != 0 {
		t.Fatalf("a failed step left %d events", len(events))
	}
	if ok, _ := st.DataStepDone(DataStepPriorityScheduling); ok {
		t.Fatal("a failed step was recorded done")
	}
	changed, err := st.CompletePrioritySchedulingStep(reasons)
	if err != nil || changed != 1 {
		t.Fatalf("the next start changed %d err=%v", changed, err)
	}
	if ok, _ := st.DataStepDone(DataStepPriorityScheduling); !ok {
		t.Fatal("the step was not recorded done")
	}
	if row, _ := st.GetDeployment(dep.ID); row.PriorityScheduling {
		t.Fatal("the next start left the switch on")
	}
	// A second completer (a start that judged the rows before the first one
	// recorded the step) is a clean no-op: no error, no row changed, no
	// event written, the record kept.
	other, err := st.CreateDeployment(&Deployment{Name: "q", ServedName: "q", PriorityScheduling: true})
	if err != nil {
		t.Fatal(err)
	}
	changed, err = st.CompletePrioritySchedulingStep(map[uint]PriorityOffReason{other.ID: {Code: "PRIORITY_SCHEDULING_TARGET_UNVERIFIED"}})
	if err != nil || changed != 0 {
		t.Fatalf("a second completion = %d, %v; want a no-op", changed, err)
	}
	if row, _ := st.GetDeployment(other.ID); !row.PriorityScheduling {
		t.Fatal("a second completion turned a switch off")
	}
	if events, _ := st.DeploymentEventsByCode(other.ID, []string{EventDeploymentPrioritySchedulingOff}, 10); len(events) != 0 {
		t.Fatalf("a second completion wrote %d events", len(events))
	}
}

// A database already migrated by a build whose last migration is 255 (no
// data_steps yet) takes data_steps, and the migrations numbered after it, on
// the next start and is then at the head of the list for every reader that
// compares the markers as the list's ordered prefix (cluster upgrade,
// backup restore). That is why data_steps is numbered after 255: slotted in
// below a shipped version, it would make such a database's markers differ
// from the list.
func TestDataStepsMigrationFollowsADatabaseAlreadyAt255(t *testing.T) {
	var shipped []migration
	after := 0
	for _, m := range plainMigrations {
		if m.Version <= 255 {
			shipped = append(shipped, m)
		} else {
			after++
		}
	}
	if last := shipped[len(shipped)-1]; last.Version != 255 || last.Name == "data_steps" {
		t.Fatalf("the list up to 255 ends at %d %q, want 255 without data_steps", last.Version, last.Name)
	}
	if ds := migrationByName(t, "data_steps"); ds.Version <= 255 {
		t.Fatalf("data_steps is migration %d, want one after 255", ds.Version)
	}
	db, err := gorm.Open(sqlite.Open(sharedMemoryDSN(t, "at-255")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, shipped); err != nil {
		t.Fatalf("migrate to 255: %v", err)
	}
	if pending, err := pendingMigrationsOf(db, plainMigrations); err != nil || pending != after {
		t.Fatalf("a database at 255 = %d pending (%v), want the %d after it, data_steps first", pending, err, after)
	}
	if err := migrateDB(db, plainMigrations); err != nil {
		t.Fatalf("migrate from 255: %v", err)
	}
	if pending, err := pendingMigrationsOf(db, plainMigrations); err != nil || pending != 0 {
		t.Fatalf("after the start = %d pending (%v), want none", pending, err)
	}
	if !db.Migrator().HasTable(&DataStep{}) {
		t.Fatal("data_steps was not created")
	}
}
