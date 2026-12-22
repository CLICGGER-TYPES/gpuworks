package store

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestRetiredCacheDispositionMigration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(memdb.DSN(t, "retired-cache-disposition")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
		t.Fatal(err)
	}
	var steps []migration
	for _, step := range migrations {
		if step.Name == "retired_cache_dispositions" {
			steps = append(steps, step)
		}
	}
	if len(steps) != 1 {
		t.Fatalf("found %d disposition migrations", len(steps))
	}
	if err := db.Exec(`CREATE TRIGGER reject_marker BEFORE INSERT ON schema_migrations BEGIN SELECT RAISE(ABORT, 'injected marker write failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, steps); err == nil || db.Migrator().HasTable(&RetiredCacheDisposition{}) {
		t.Fatalf("failed migration left audit schema: %v", err)
	}
	if err := db.Exec("DROP TRIGGER reject_marker").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrateDB(db, steps); err != nil {
			t.Fatal(err)
		}
	}
	var marker SchemaMigration
	if err := db.First(&marker, steps[0].Version).Error; err != nil || marker.Name != steps[0].Name {
		t.Fatal(marker, err)
	}
	if !db.Migrator().HasIndex(&RetiredCacheDisposition{}, "SharedRemovalID") {
		t.Fatal("shared removal ID index missing")
	}
}
