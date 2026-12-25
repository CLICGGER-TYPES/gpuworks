package store

import (
	"database/sql"
	"errors"
	"testing"

	"gorm.io/gorm"
)

// Migration 335 records an empty ownership marker on every existing
// deployment without changing its real extra_args; it is idempotent, and a
// failure rolls back the column and marker together.
func TestDeploymentGeneratedTaskArgsMigration(t *testing.T) {
	const legacyExtraArgs = "--max-model-len 8192 --runner pooling"
	open := func(t *testing.T) *gorm.DB {
		t.Helper()
		return historicalSchemaDB(t,
			`CREATE TABLE deployments (id INTEGER PRIMARY KEY, name TEXT, extra_args TEXT)`,
			`INSERT INTO deployments (id, name, extra_args) VALUES (1, 'legacy', '`+legacyExtraArgs+`')`,
		)
	}
	assertLegacyRow := func(t *testing.T, db *gorm.DB) {
		t.Helper()
		var extraArgs string
		var generatedTaskArgs sql.NullString
		if err := db.Raw(`SELECT extra_args, generated_task_args FROM deployments WHERE id = 1`).Row().Scan(&extraArgs, &generatedTaskArgs); err != nil {
			t.Fatal(err)
		}
		if extraArgs != legacyExtraArgs || !generatedTaskArgs.Valid || generatedTaskArgs.String != "" {
			t.Fatalf("legacy row = extra_args %q, generated_task_args %+v; want %q and empty", extraArgs, generatedTaskArgs, legacyExtraArgs)
		}
	}

	m := migrationByVersion(t, 335)
	if m.Name != "deployment_generated_task_args" {
		t.Fatalf("migration 335 = %q, want deployment_generated_task_args", m.Name)
	}

	db := open(t)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if !columnsOf(t, db, "deployments")["generated_task_args"] {
		t.Fatal("generated_task_args was not added")
	}
	assertLegacyRow(t, db)
	var marker SchemaMigration
	if err := db.First(&marker, m.Version).Error; err != nil || marker.Name != m.Name {
		t.Fatalf("marker = %+v err=%v", marker, err)
	}

	if err := m.Apply(db); err != nil {
		t.Fatalf("re-applying the migration body: %v", err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("re-running the migration: %v", err)
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("marker count = %d err=%v", markers, err)
	}

	rollback := open(t)
	want := errors.New("injected deployment_generated_task_args failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := migrateDB(rollback, []migration{failing}); !errors.Is(err, want) {
		t.Fatalf("failing migration error = %v, want %v", err, want)
	}
	if columnsOf(t, rollback, "deployments")["generated_task_args"] {
		t.Fatal("generated_task_args survived the failed migration")
	}
	var extraAfterFailure string
	if err := rollback.Raw(`SELECT extra_args FROM deployments WHERE id = 1`).Row().Scan(&extraAfterFailure); err != nil || extraAfterFailure != legacyExtraArgs {
		t.Fatalf("extra_args after failure = %q err=%v, want %q", extraAfterFailure, err, legacyExtraArgs)
	}
	markers = 0
	if err := rollback.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("failed migration marker count = %d err=%v", markers, err)
	}
	if err := migrateDB(rollback, []migration{m}); err != nil {
		t.Fatalf("restart after rollback: %v", err)
	}
	assertLegacyRow(t, rollback)
}
