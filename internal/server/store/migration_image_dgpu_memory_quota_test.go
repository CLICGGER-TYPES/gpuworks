package store

import (
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestImageDGPUMemoryQuotaMigration(t *testing.T) {
	const version = 302
	const column = "DGPUSupported"

	step := migrationByVersion(t, version)
	db := openImageBeforeCapabilities(t, "image-dgpu-quota-upgrade")
	if err := migrateDB(db, []migration{step}); err != nil || !db.Migrator().HasColumn(&Image{}, column) {
		t.Fatalf("upgrade did not add %s: %v", column, err)
	}
	var marker SchemaMigration
	if err := db.First(&marker, version).Error; err != nil || marker.Name != "image_dgpu_memory_quota" {
		t.Fatalf("migration marker = %+v, err=%v", marker, err)
	}
	read := func() Image {
		t.Helper()
		var row Image
		err := db.Select("image_ref", "kv_memory_tier", "vllm_omni", "dgpu_supported").Take(&row, 1).Error
		if err != nil || row.ImageRef != "example/runner:1" || row.KVMemoryTier != "supported" || row.VLLMOmni == nil || !*row.VLLMOmni {
			t.Fatalf("lost existing image, KV metadata or Omni declaration: %+v, err=%v", row, err)
		}
		return row
	}
	if read().DGPUSupported != nil {
		t.Fatal("an existing row must start with no quota failure declared")
	}
	if err := db.Exec("UPDATE image_versions SET dgpu_supported = false WHERE id = 1").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatalf("rerun with marker: %v", err)
	}
	if err := db.Delete(&SchemaMigration{}, version).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatalf("rerun without marker: %v", err)
	}
	if dgpu := read().DGPUSupported; dgpu == nil || *dgpu {
		t.Fatal("rerun without marker reset the explicit false declaration")
	}

	rollback := openImageBeforeCapabilities(t, "image-dgpu-quota-rollback")
	want := errors.New("injected failure after adding quota column")
	failure := migration{Version: step.Version, Name: step.Name, Apply: func(tx *gorm.DB) error {
		if err := step.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failure); !errors.Is(err, want) {
		t.Fatalf("injected failure = %v", err)
	}
	var markers int64
	err := rollback.Model(&SchemaMigration{}).Where("version = ?", version).Count(&markers).Error
	if err != nil || markers != 0 || rollback.Migrator().HasColumn(&Image{}, column) ||
		!rollback.Migrator().HasColumn(&Image{}, "KVMemoryTier") {
		t.Fatalf("rollback did not restore the previous image schema: markers=%d, err=%v", markers, err)
	}
	if err := migrateDB(rollback, []migration{step}); err != nil || !rollback.Migrator().HasColumn(&Image{}, column) {
		t.Fatalf("restart after rollback: %v", err)
	}
}

func openImageBeforeCapabilities(t *testing.T, name string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+name+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE image_versions (id INTEGER PRIMARY KEY, image_ref TEXT NOT NULL)").Error; err != nil {
		t.Fatal(err)
	}
	kv := migrationByVersion(t, 258)
	if err := migrateDB(db, []migration{kv, migrationByVersion(t, 290)}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO image_versions (id, image_ref, kv_memory_tier, vllm_omni) VALUES (1, 'example/runner:1', 'supported', true)").Error; err != nil {
		t.Fatal(err)
	}
	return db
}
