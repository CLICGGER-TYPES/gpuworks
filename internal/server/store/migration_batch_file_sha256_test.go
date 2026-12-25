package store

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Migration 312 adds batch_files.sha256 (ADR 0120 decision 1). Existing rows
// stay empty: nothing in the database knows their digest, and the member
// holding the bytes fills it in. The column and marker commit together; a
// failure leaves neither, and a restart after it applies the migration.
func TestBatchFileSHA256Migration(t *testing.T) {
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(memdb.DSN(t, name)), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("CREATE TABLE batch_files (id TEXT PRIMARY KEY, user_id INTEGER NOT NULL DEFAULT 0, api_key_id INTEGER NOT NULL DEFAULT 0, purpose TEXT NOT NULL, filename TEXT NOT NULL, bytes INTEGER NOT NULL DEFAULT 0, lines INTEGER NOT NULL DEFAULT 0, endpoint TEXT NOT NULL DEFAULT '', created_at DATETIME)").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("INSERT INTO batch_files (id, purpose, filename, bytes, created_at) VALUES ('file-000000000000000000000001', 'batch', 'old.jsonl', 10, '2026-12-01 00:00:00')").Error; err != nil {
			t.Fatal(err)
		}
		return db
	}
	m := migrationByVersion(t, 312)

	db := open("batch-file-sha256")
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if !db.Migrator().HasColumn(&BatchFile{}, "SHA256") {
		t.Fatal("sha256 was not added")
	}
	var row struct {
		Filename string
		SHA256   string `gorm:"column:sha256"`
	}
	if err := db.Raw("SELECT filename, sha256 FROM batch_files WHERE id = 'file-000000000000000000000001'").Scan(&row).Error; err != nil || row.Filename != "old.jsonl" || row.SHA256 != "" {
		t.Fatalf("existing file = %+v err=%v", row, err)
	}
	var marker SchemaMigration
	if err := db.First(&marker, 312).Error; err != nil || marker.Name != "batch_file_sha256" {
		t.Fatalf("marker = %+v err=%v", marker, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("not idempotent: %v", err)
	}
	if err := db.Exec("DELETE FROM schema_migrations WHERE version = 312").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("rerun without marker: %v", err)
	}

	rollback := open("batch-file-sha256-rollback")
	want := errors.New("injected batch_file_sha256 failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, want) {
		t.Fatalf("error = %v", err)
	}
	if rollback.Migrator().HasColumn(&BatchFile{}, "SHA256") {
		t.Fatal("the column survived the failed migration")
	}
	var count int64
	if err := rollback.Model(&SchemaMigration{}).Where("version = ?", 312).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("marker count = %d err=%v", count, err)
	}
	if err := migrateDB(rollback, []migration{m}); err != nil || !rollback.Migrator().HasColumn(&BatchFile{}, "SHA256") {
		t.Fatalf("restart after rollback: err=%v", err)
	}
}

// The material pass lists only the files with a digest; the takeover asks
// only about the ids on its member's disk, and the conditional write lets one
// member record a digest.
func TestBatchFileDigestReadsAndTakeOver(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	digest := strings.Repeat("a", 64)
	for _, f := range []BatchFile{
		{ID: "file-000000000000000000000001", Purpose: BatchFilePurposeInput, Filename: "a.jsonl", Bytes: 5, SHA256: digest},
		{ID: "file-000000000000000000000002", Purpose: BatchFilePurposeInput, Filename: "old.jsonl"},
		{ID: "file-000000000000000000000003", Purpose: BatchFilePurposeOutput, Filename: "old-out.jsonl"},
	} {
		if err := s.InTenant(DefaultTenantID).CreateBatchFile(&f); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.BatchFileDigestsAcrossTenants(ctx)
	if err != nil || len(got) != 1 || got[0] != (BatchFileDigest{ID: "file-000000000000000000000001", SHA256: digest, Bytes: 5}) {
		t.Fatalf("digests = %+v, %v", got, err)
	}
	without, err := s.BatchFilesWithoutDigest(ctx, []string{"file-000000000000000000000001", "file-000000000000000000000002", "file-ffffffffffffffffffffffff"})
	if err != nil || !slices.Equal(without, []string{"file-000000000000000000000002"}) {
		t.Fatalf("without digest = %v, %v", without, err)
	}
	if none, err := s.BatchFilesWithoutDigest(ctx, nil); err != nil || len(none) != 0 {
		t.Fatalf("without digest of no ids = %v, %v", none, err)
	}
	other := strings.Repeat("b", 64)
	if won, err := s.TakeOverBatchFileDigest(ctx, "file-000000000000000000000002", other); err != nil || !won {
		t.Fatalf("first takeover = %v, %v", won, err)
	}
	if won, err := s.TakeOverBatchFileDigest(ctx, "file-000000000000000000000002", digest); err != nil || won {
		t.Fatalf("second takeover = %v, %v", won, err)
	}
	if f, err := s.InTenant(DefaultTenantID).GetBatchFile("file-000000000000000000000002"); err != nil || f.SHA256 != other {
		t.Fatalf("row after takeovers = %+v, %v", f, err)
	}
	if _, err := s.TakeOverBatchFileDigest(ctx, "file-000000000000000000000003", "not-a-digest"); err == nil {
		t.Fatal("a malformed digest was recorded")
	}
}
