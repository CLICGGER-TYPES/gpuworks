package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestMooncakeMigrationRollbackAndReplay(t *testing.T) {
	db := openImageBeforeCapabilities(t, "mooncake-restart")
	if err := migrateDB(db, []migration{migrationByVersion(t, 302)}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE image_versions SET dgpu_supported = true WHERE id=1").Error; err != nil {
		t.Fatal(err)
	}
	step := migrationByVersion(t, 323)
	if step.Name != "image_mooncake" {
		t.Fatalf("unexpected migration %v", step.Name)
	}
	failure := step
	want := errors.New("abort after adding mooncake column")
	failure.Apply = func(tx *gorm.DB) error {
		if err := step.Apply(tx); err != nil {
			return err
		}
		return want
	}
	if err := applyMigration(db, failure); !errors.Is(err, want) || db.Migrator().HasColumn(&Image{}, "MooncakeSupported") {
		t.Fatalf("rollback failed: %v", err)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", step.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("rollback left markers=%d, err=%v", markers, err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatal(err)
	}
	read := func() *bool {
		var row Image
		if err := db.Select("mooncake_supported", "kv_memory_tier", "vllm_omni", "dgpu_supported").Take(&row, 1).Error; err != nil {
			t.Fatal(err)
		}
		if row.KVMemoryTier != "supported" || row.VLLMOmni == nil || !*row.VLLMOmni || row.DGPUSupported == nil || !*row.DGPUSupported {
			t.Fatal("existing image capabilities changed")
		}
		return row.MooncakeSupported
	}
	if read() != nil {
		t.Fatal("historical capability must remain unknown")
	}
	if err := db.Exec("UPDATE image_versions SET mooncake_supported = false WHERE id=1").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&SchemaMigration{}, step.Version).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{step}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got == nil || *got {
		t.Fatal("replay erased a known refusal")
	}
}
