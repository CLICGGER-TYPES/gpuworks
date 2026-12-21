package store

import (
	"errors"
	"path/filepath"
	"testing"

	"gorm.io/gorm"
)

func TestImagePDIPCMigration(t *testing.T) {
	db := openSQLiteFile(t, filepath.Join(t.TempDir(), "images.db"))
	if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE image_versions (id INTEGER PRIMARY KEY, image_ref TEXT NOT NULL, dgpu_supported BOOLEAN, mooncake_supported BOOLEAN)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO image_versions VALUES (1, 'test:runner', false, true)").Error; err != nil {
		t.Fatal(err)
	}
	step := migrationByVersion(t, 331)
	want := errors.New("abort after adding PPU IPC column")
	failure := step
	failure.Apply = func(tx *gorm.DB) error {
		if err := step.Apply(tx); err != nil {
			return err
		}
		return want
	}
	if err := applyMigration(db, failure); !errors.Is(err, want) || db.Migrator().HasColumn(&Image{}, "PDIPC") {
		t.Fatalf("rollback failed: %v", err)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", step.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("rollback left markers=%d, err=%v", markers, err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatal(err)
	}
	assertRecorded := func() {
		t.Helper()
		if err := db.Model(&SchemaMigration{}).Where("version = ?", step.Version).Count(&markers).Error; err != nil || markers != 1 {
			t.Fatalf("expected one migration marker, got %d, err=%v", markers, err)
		}
	}
	assertRecorded()
	var row Image
	if err := db.First(&row, 1).Error; err != nil {
		t.Fatal(err)
	}
	if row.PDIPC != nil || row.MooncakeSupported == nil || !*row.MooncakeSupported || row.DGPUSupported == nil || *row.DGPUSupported || row.ImageRef != "test:runner" {
		t.Fatalf("upgrade changed an existing declaration or assumed IPC support: %+v", row)
	}
	if err := db.Model(&row).UpdateColumn("pd_ipc_supported", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&SchemaMigration{}, step.Version).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatal(err)
	}
	assertRecorded()
	var after Image
	if err := db.First(&after, 1).Error; err != nil || after.PDIPC == nil || *after.PDIPC {
		t.Fatalf("reapplying migration lost the declared refusal: %+v, err=%v", after, err)
	}
}
