package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Migration 326 creates batch_result_segments (ADR 0120 decision 1.4). The
// table and marker commit together; a failure rolls both back, and a restart
// applies the migration cleanly.
func TestBatchResultSegmentsMigration(t *testing.T) {
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(memdb.DSN(t, name)), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
			t.Fatal(err)
		}
		return db
	}
	m := migrationByVersion(t, 326)
	if m.Name != "batch_result_segments" {
		t.Fatalf("migration 326 = %q, want batch_result_segments", m.Name)
	}

	db := open("batch-result-segments")
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	if !db.Migrator().HasTable(&BatchResultSegment{}) {
		t.Fatal("batch_result_segments table was not created")
	}
	for _, col := range []string{"BatchID", "Seq", "SHA256", "Bytes"} {
		if !db.Migrator().HasColumn(&BatchResultSegment{}, col) {
			t.Fatalf("batch_result_segments.%s missing", col)
		}
	}
	var marker SchemaMigration
	if err := db.First(&marker, 326).Error; err != nil || marker.Name != "batch_result_segments" {
		t.Fatalf("marker = %+v err=%v", marker, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("not idempotent: %v", err)
	}
	if err := db.Exec("DELETE FROM schema_migrations WHERE version = 326").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("rerun without marker: %v", err)
	}

	rollback := open("batch-result-segments-rollback")
	want := errors.New("injected batch_result_segments failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, want) {
		t.Fatalf("error = %v", err)
	}
	if rollback.Migrator().HasTable(&BatchResultSegment{}) {
		t.Fatal("the table survived the failed migration")
	}
	var count int64
	if err := rollback.Model(&SchemaMigration{}).Where("version = ?", 326).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("marker count = %d err=%v", count, err)
	}
	if err := migrateDB(rollback, []migration{m}); err != nil || !rollback.Migrator().HasTable(&BatchResultSegment{}) {
		t.Fatalf("restart after rollback: err=%v", err)
	}
}

// AppendBatchResultSegment appends segments in order, is idempotent on retry
// of the same segment at the same index, rejects conflicting or out-of-order
// appends, clears segments on FinishBatch, and keeps tenant isolation intact
// under tenantguard.
func TestBatchResultSegmentsStoreLifecycleAndTenantIsolation(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	t1 := s.InTenant(DefaultTenantID)
	t2 := secondTenant(t, s)

	b1 := &Batch{
		ID: "batch_000000000000000000000001", Endpoint: "/v1/chat/completions",
		InputFileID: "file-000000000000000000000001", CompletionWindow: "24h",
		Status: BatchInProgress, Total: 10, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	b2 := &Batch{
		ID: "batch_000000000000000000000002", Endpoint: "/v1/chat/completions",
		InputFileID: "file-000000000000000000000002", CompletionWindow: "24h",
		Status: BatchInProgress, Total: 5, CreatedAt: now.Add(time.Second), ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := t1.CreateBatch(b1, nil); err != nil {
		t.Fatal(err)
	}
	if err := t2.CreateBatch(b2, nil); err != nil {
		t.Fatal(err)
	}

	seg0 := BatchResultSegment{SHA256: strings.Repeat("a", 64), Bytes: 128}
	seg1 := BatchResultSegment{SHA256: strings.Repeat("b", 64), Bytes: 256}
	segConflict := BatchResultSegment{SHA256: strings.Repeat("c", 64), Bytes: 128}
	segTenant2 := BatchResultSegment{SHA256: strings.Repeat("d", 64), Bytes: 64}

	// Out-of-order index (gap) is refused.
	if err := s.AppendBatchResultSegment(ctx, b1.ID, seg0, 1); !errors.Is(err, ErrBatchSegmentConflict) {
		t.Fatalf("gap append = %v, want ErrBatchSegmentConflict", err)
	}
	// Malformed digest or non-positive bytes is refused.
	if err := s.AppendBatchResultSegment(ctx, b1.ID, BatchResultSegment{SHA256: "short", Bytes: 10}, 0); err == nil {
		t.Fatal("malformed digest accepted")
	}
	if err := s.AppendBatchResultSegment(ctx, b1.ID, BatchResultSegment{SHA256: seg0.SHA256, Bytes: 0}, 0); err == nil {
		t.Fatal("zero bytes accepted")
	}
	if err := s.AppendBatchResultSegment(ctx, "batch_missing", seg0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing batch append = %v, want ErrNotFound", err)
	}

	// Append seg0, retry seg0 idempotently, reject conflict at index 0, append seg1.
	if err := s.AppendBatchResultSegment(ctx, b1.ID, seg0, 0); err != nil {
		t.Fatalf("append seg0: %v", err)
	}
	if err := s.AppendBatchResultSegment(ctx, b1.ID, seg0, 0); err != nil {
		t.Fatalf("idempotent retry seg0: %v", err)
	}
	if err := s.AppendBatchResultSegment(ctx, b1.ID, segConflict, 0); !errors.Is(err, ErrBatchSegmentConflict) {
		t.Fatalf("conflicting seg at 0 = %v, want ErrBatchSegmentConflict", err)
	}
	if err := s.AppendBatchResultSegment(ctx, b1.ID, seg1, 1); err != nil {
		t.Fatalf("append seg1: %v", err)
	}
	if err := s.AppendBatchResultSegment(ctx, b2.ID, segTenant2, 0); err != nil {
		t.Fatalf("append tenant2 seg: %v", err)
	}

	// Tenant isolation: BatchResultSegmentsOf sees only own tenant's batches.
	got1, err := t1.BatchResultSegmentsOf([]string{b1.ID, b2.ID})
	if err != nil {
		t.Fatal(err)
	}
	want1 := []BatchResultSegment{
		{BatchID: b1.ID, Seq: 0, SHA256: seg0.SHA256, Bytes: seg0.Bytes},
		{BatchID: b1.ID, Seq: 1, SHA256: seg1.SHA256, Bytes: seg1.Bytes},
	}
	if !slices.Equal(got1[b1.ID], want1) || len(got1[b2.ID]) != 0 {
		t.Fatalf("t1 segments = %+v, want only b1", got1)
	}
	got2, err := t2.BatchResultSegmentsOf([]string{b1.ID, b2.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got2[b1.ID]) != 0 || len(got2[b2.ID]) != 1 || got2[b2.ID][0].SHA256 != segTenant2.SHA256 {
		t.Fatalf("t2 segments = %+v, want only b2", got2)
	}

	// Cross-tenant reads return both tenants' unfinished segments.
	across, err := s.BatchResultSegmentsAcrossTenants([]string{b1.ID, b2.ID})
	if err != nil || len(across[b1.ID]) != 2 || len(across[b2.ID]) != 1 {
		t.Fatalf("BatchResultSegmentsAcrossTenants = %+v, err=%v", across, err)
	}
	rows, err := s.BatchResultSegmentRows(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("BatchResultSegmentRows = %+v, err=%v", rows, err)
	}

	// Finishing b1 deletes its segments atomically and refuses further appends.
	if err := s.FinishBatch(b1.ID, BatchFinish{
		Status: BatchCompleted, At: now.Add(time.Minute), Completed: 10,
		Output: &BatchFile{ID: "file-000000000000000000000099", Purpose: BatchFilePurposeOutput, Filename: "out.jsonl", Bytes: 384, SHA256: strings.Repeat("e", 64)},
	}); err != nil {
		t.Fatalf("FinishBatch: %v", err)
	}
	after1, err := t1.BatchResultSegmentsOf([]string{b1.ID})
	if err != nil || len(after1[b1.ID]) != 0 {
		t.Fatalf("finished b1 segments = %+v, err=%v", after1, err)
	}
	if err := s.AppendBatchResultSegment(ctx, b1.ID, segConflict, 2); !errors.Is(err, ErrBatchTerminal) {
		t.Fatalf("append after finish = %v, want ErrBatchTerminal", err)
	}

	// Only unfinished b2's segment remains in BatchResultSegmentRows.
	rows, err = s.BatchResultSegmentRows(ctx)
	if err != nil || len(rows) != 1 || rows[0].BatchID != b2.ID {
		t.Fatalf("BatchResultSegmentRows after finish = %+v, err=%v", rows, err)
	}
}
