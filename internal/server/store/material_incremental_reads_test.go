package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func explainMaterialPlan(t *testing.T, db *gorm.DB, sql string, vars ...any) string {
	t.Helper()
	var plan []struct {
		ID, Parent, Notused int
		Detail              string
	}
	if err := db.Raw("EXPLAIN QUERY PLAN "+sql, vars...).Scan(&plan).Error; err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN %s: %v", sql, err)
	}
	var details []string
	for _, step := range plan {
		details = append(details, step.Detail)
	}
	return strings.Join(details, "; ")
}

// Migration 328 creates all partial material indexes idempotently (including
// upgrading a schema-327 database), rolls back cleanly on failure, leaves
// missing tables alone, and does not hijack queries that do not state the
// non-empty material predicate.
func TestMaterialWantedIndexesMigration(t *testing.T) {
	m := migrationByName(t, "material_wanted_indexes")
	if m.Version != 328 || LatestMigration(false) < m.Version {
		t.Fatalf("material_wanted_indexes is migration %d, want 328 at or before head (%d)", m.Version, LatestMigration(false))
	}

	open := func(suffix string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(memdb.DSN(t, "material-idx-"+suffix)), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(
			&SchemaMigration{},
			&Image{}, &InferenceModel{}, &InferenceSpecRow{},
			&Deployment{}, &Instance{}, &BenchmarkPoint{},
			&Model{}, &BenchmarkRun{}, &BatchFile{},
		); err != nil {
			t.Fatal(err)
		}
		return db
	}
	hasIndex := func(db *gorm.DB, spec materialIndexSpec) bool {
		t.Helper()
		var n int64
		if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ? AND tbl_name = ?", spec.name, spec.table).Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n == 1
	}

	db := open("main")
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range materialWantedIndexes {
		if !hasIndex(db, spec) {
			t.Fatalf("index %s on %s was not created", spec.name, spec.table)
		}
	}
	// Re-running with or without marker is idempotent.
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if err := db.Exec("DELETE FROM schema_migrations WHERE version = ?", m.Version).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("rerun without marker: %v", err)
	}

	// Failure after creating indexes rolls back both indexes and marker.
	rollback := open("rollback")
	wantErr := errors.New("injected failure after material indexes")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return wantErr
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, wantErr) {
		t.Fatalf("applyMigration err = %v, want %v", err, wantErr)
	}
	for _, spec := range materialWantedIndexes {
		if hasIndex(rollback, spec) {
			t.Fatalf("index %s survived failed migration", spec.name)
		}
	}

	// Upgrade from a real schema-327 database applies migration 328 cleanly.
	_, upDB := databaseThrough(t, 327)
	if err := migrateDB(upDB, []migration{m}); err != nil {
		t.Fatalf("upgrade 327 -> 328: %v", err)
	}
	for _, spec := range materialWantedIndexes {
		if !hasIndex(upDB, spec) {
			t.Fatalf("upgrade 327 -> 328: index %s on %s missing", spec.name, spec.table)
		}
	}

	// Bare database without those tables succeeds without creating them.
	bare, err := gorm.Open(sqlite.Open(memdb.DSN(t, "material-idx-bare")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(bare, []migration{m}); err != nil {
		t.Fatalf("bare db migration: %v", err)
	}
	if bare.Migrator().HasTable("batch_files") {
		t.Fatal("bare db unexpectedly created batch_files")
	}
}

// Every query executed by material wanted-set derivation (counts, keyset full
// pages, incremental new-row pages, and incremental updated_at pages) uses an
// index with no full-table scan and no temporary B-tree sort (ADR 0148
// decision 4).
func TestMaterialIncrementalReadQueryPlans(t *testing.T) {
	st := newTestStore(t)
	db := uncheckedDB(st.db)

	type tableCase struct {
		table     string
		col       string
		idIdx     string
		updIdx    string
		hasUpdate bool
	}
	tables := []tableCase{
		{"image_versions", "offline_blob_path", "idx_image_versions_material_id", "idx_image_versions_material_updated", true},
		{"inference_models", "package_digest", "idx_inference_models_material_id", "idx_inference_models_material_updated", true},
		{"inference_specs", "package_digest", "idx_inference_specs_material_id", "idx_inference_specs_material_updated", true},
		{"deployments", "template_snapshot", "idx_deployments_material_id", "idx_deployments_material_updated", true},
		{"instances", "spec", "idx_instances_material_id", "idx_instances_material_updated", true},
		{"benchmark_points", "detail_path", "idx_benchmark_points_material_id", "idx_benchmark_points_material_updated", true},
		{"models", "logo_path", "idx_models_material_id", "idx_models_material_updated", true},
		{"benchmark_runs", "tokenizer_ref", "idx_benchmark_runs_material_id", "idx_benchmark_runs_material_updated", true},
		{"batch_files", "sha256", "idx_batch_files_material_id", "", false},
	}

	for _, tc := range tables {
		// 1. Count query uses an index (never a bare table scan or temp B-tree).
		countPlan := explainMaterialPlan(t, db, "SELECT COUNT(*) FROM "+tc.table+" WHERE "+tc.col+" <> ''")
		if (!strings.Contains(countPlan, "USING INDEX ") && !strings.Contains(countPlan, "USING COVERING INDEX ")) || strings.Contains(countPlan, "TEMP B-TREE") {
			t.Errorf("%s count plan = %q, want indexed scan without TEMP B-TREE", tc.table, countPlan)
		}

		// 2. Full / new-row keyset pagination uses the partial id index without temp B-tree.
		var idCursor any = uint(0)
		if !tc.hasUpdate {
			idCursor = "file-0000"
		}
		idPlan := explainMaterialPlan(t, db, "SELECT id FROM "+tc.table+" WHERE "+tc.col+" <> '' AND id > ? ORDER BY id LIMIT ?", idCursor, materialReadPageSize)
		if !strings.Contains(idPlan, tc.idIdx) || strings.Contains(idPlan, "TEMP B-TREE") {
			t.Errorf("%s id-keyset plan = %q, want %s without TEMP B-TREE", tc.table, idPlan, tc.idIdx)
		}

		// 3. Incremental updated_at keyset query uses the partial updated_at index without temp B-tree.
		if tc.hasUpdate {
			updPlan := explainMaterialPlan(t, db,
				"SELECT id, COALESCE(CAST(updated_at AS TEXT), '') AS updated_text FROM "+tc.table+
					" WHERE "+tc.col+" <> '' AND (updated_at, id) > (?, ?) ORDER BY updated_at, id LIMIT ?",
				"2026-12-18 12:00:00+00:00", uint(10), materialReadPageSize,
			)
			if !strings.Contains(updPlan, tc.updIdx) || strings.Contains(updPlan, "TEMP B-TREE") {
				t.Errorf("%s updated-keyset plan = %q, want %s without TEMP B-TREE", tc.table, updPlan, tc.updIdx)
			}
		} else {
			// batch_files incremental insert scan uses INTEGER PRIMARY KEY (rowid>?).
			rowidPlan := explainMaterialPlan(t, db,
				"SELECT rowid AS row_id, id, sha256, bytes FROM batch_files WHERE rowid > ? AND sha256 <> '' ORDER BY rowid LIMIT ?",
				int64(10), materialReadPageSize,
			)
			if !strings.Contains(rowidPlan, "INTEGER PRIMARY KEY") || strings.Contains(rowidPlan, "TEMP B-TREE") {
				t.Errorf("batch_files rowid-keyset plan = %q, want INTEGER PRIMARY KEY without TEMP B-TREE", rowidPlan)
			}
		}

		// 4. Queries without the partial predicate do NOT pick the partial indexes.
		plainPlan := explainMaterialPlan(t, db, "SELECT id FROM "+tc.table+" ORDER BY id LIMIT 10")
		if strings.Contains(plainPlan, tc.idIdx) || (tc.updIdx != "" && strings.Contains(plainPlan, tc.updIdx)) {
			t.Errorf("%s plain query hijacked by partial index: %q", tc.table, plainPlan)
		}
	}

	// batch_files total count and rowid anchor check use covering/PK indexes.
	bfTotalPlan := explainMaterialPlan(t, db, "SELECT COUNT(*) FROM batch_files")
	if !strings.Contains(bfTotalPlan, "COVERING INDEX") || strings.Contains(bfTotalPlan, "TEMP B-TREE") {
		t.Errorf("batch_files total count plan = %q, want COVERING INDEX without TEMP B-TREE", bfTotalPlan)
	}
	bfAnchorPlan := explainMaterialPlan(t, db, "SELECT id, sha256 FROM batch_files WHERE rowid = ?", int64(10))
	if !strings.Contains(bfAnchorPlan, "INTEGER PRIMARY KEY") || strings.Contains(bfAnchorPlan, "TEMP B-TREE") {
		t.Errorf("batch_files anchor plan = %q, want INTEGER PRIMARY KEY without TEMP B-TREE", bfAnchorPlan)
	}

	// batch_result_segments: composite PK (batch_id, seq) covers count and full
	// keyset pagination, and rowid covers anchor checks and incremental appends.
	segCountPlan := explainMaterialPlan(t, db, "SELECT COUNT(*) FROM batch_result_segments")
	if !strings.Contains(segCountPlan, "COVERING INDEX") || strings.Contains(segCountPlan, "TEMP B-TREE") {
		t.Errorf("batch_result_segments count plan = %q, want COVERING INDEX without TEMP B-TREE", segCountPlan)
	}
	segAnchorPlan := explainMaterialPlan(t, db, "SELECT batch_id, seq, sha256 FROM batch_result_segments WHERE rowid = ?", int64(10))
	if !strings.Contains(segAnchorPlan, "INTEGER PRIMARY KEY") || strings.Contains(segAnchorPlan, "TEMP B-TREE") {
		t.Errorf("batch_result_segments anchor plan = %q, want INTEGER PRIMARY KEY without TEMP B-TREE", segAnchorPlan)
	}
	segPKPlan := explainMaterialPlan(t, db,
		"SELECT rowid AS row_id, batch_id, seq, sha256, bytes FROM batch_result_segments WHERE (batch_id, seq) > (?, ?) ORDER BY batch_id, seq LIMIT ?",
		"batch_0001", 1, materialReadPageSize,
	)
	if !strings.Contains(segPKPlan, "USING INDEX") || strings.Contains(segPKPlan, "TEMP B-TREE") {
		t.Errorf("batch_result_segments pk-keyset plan = %q, want USING INDEX without TEMP B-TREE", segPKPlan)
	}
	segRowidPlan := explainMaterialPlan(t, db,
		"SELECT rowid AS row_id, batch_id, seq, sha256, bytes FROM batch_result_segments WHERE rowid > ? ORDER BY rowid LIMIT ?",
		int64(10), materialReadPageSize,
	)
	if !strings.Contains(segRowidPlan, "INTEGER PRIMARY KEY") || strings.Contains(segRowidPlan, "TEMP B-TREE") {
		t.Errorf("batch_result_segments rowid-keyset plan = %q, want INTEGER PRIMARY KEY without TEMP B-TREE", segRowidPlan)
	}
}

// Keyset pagination spans multiple pages (> materialReadPageSize) cleanly across
// tenants, and incremental reads return 0 rows when idle, catch inserts even
// with backdated updated_at, catch updates to existing rows, and report live
// partial-index counts that detect deletions and legacy takeovers.
func TestMaterialIncrementalReadsPaginationAndWatermarks(t *testing.T) {
	st := newTestStore(t)
	ctx := t.Context()

	tenant2, err := st.CreateTenant(ctx, NewTenant{Slug: "t2-inc", Name: "Tenant 2"}, func() *TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t2ID := tenant2.Tenant.ID

	const totalBatch = materialReadPageSize + 75
	digestA := strings.Repeat("a", 64)
	digestB := strings.Repeat("b", 64)
	batchRows := make([]BatchFile, 0, totalBatch)
	for i := range totalBatch {
		tid := DefaultTenantID
		if i%2 == 1 {
			tid = t2ID
		}
		batchRows = append(batchRows, BatchFile{
			ID:        fmt.Sprintf("file-%024d", i),
			TenantID:  tid,
			Purpose:   BatchFilePurposeInput,
			Filename:  "in.jsonl",
			Bytes:     int64(i + 1),
			SHA256:    digestA,
			CreatedAt: time.Now().UTC(),
		})
	}
	if err := uncheckedDB(st.db).CreateInBatches(&batchRows, 200).Error; err != nil {
		t.Fatal(err)
	}

	// Full paginated read sees every batch file across both tenants.
	gotBatch, batchWM, fullRefresh, err := st.BatchFileRowsSince(ctx, MaterialBatchWatermark{})
	if err != nil {
		t.Fatal(err)
	}
	if !fullRefresh || len(gotBatch) != totalBatch || batchWM.MaxRowID == 0 || batchWM.AnchorID == "" {
		t.Fatalf("full batch read = %d rows (wm=%+v full=%v), want %d", len(gotBatch), batchWM, fullRefresh, totalBatch)
	}

	// Idle incremental read returns 0 rows without triggering a full refresh.
	idleBatch, batchWM2, fullRefresh, err := st.BatchFileRowsSince(ctx, batchWM)
	if err != nil {
		t.Fatal(err)
	}
	if fullRefresh || len(idleBatch) != 0 || batchWM2 != batchWM {
		t.Fatalf("idle incremental batch read = %d rows (wm=%+v full=%v), want 0", len(idleBatch), batchWM2, fullRefresh)
	}

	// New batch file inserted after watermark is returned alone.
	extra := BatchFile{ID: "file-999999999999999999999999", TenantID: t2ID, Purpose: BatchFilePurposeInput, Filename: "new.jsonl", Bytes: 42, SHA256: digestB}
	if err := st.InTenant(t2ID).CreateBatchFile(&extra); err != nil {
		t.Fatal(err)
	}
	deltaBatch, batchWM3, fullRefresh, err := st.BatchFileRowsSince(ctx, batchWM2)
	if err != nil {
		t.Fatal(err)
	}
	if fullRefresh || len(deltaBatch) != 1 || deltaBatch[0].ID != extra.ID || batchWM3.MaxRowID <= batchWM2.MaxRowID || batchWM3.AnchorID != extra.ID {
		t.Fatalf("delta batch read = %+v (wm=%+v full=%v), want only %s", deltaBatch, batchWM3, fullRefresh, extra.ID)
	}

	// Deleting the anchor row at MaxRowID and inserting a replacement reuses
	// MaxRowID in SQLite; the anchor check detects it and falls back to full.
	if err := uncheckedDB(st.db).Where("id = ?", extra.ID).Delete(&BatchFile{}).Error; err != nil {
		t.Fatal(err)
	}
	reused := BatchFile{ID: "file-888888888888888888888888", TenantID: t2ID, Purpose: BatchFilePurposeInput, Filename: "reused.jsonl", Bytes: 55, SHA256: digestB}
	if err := st.InTenant(t2ID).CreateBatchFile(&reused); err != nil {
		t.Fatal(err)
	}
	reusedBatch, _, reusedFull, err := st.BatchFileRowsSince(ctx, batchWM3)
	if err != nil {
		t.Fatal(err)
	}
	if !reusedFull || len(reusedBatch) != totalBatch+1 {
		t.Fatalf("rowid-reuse batch read: full=%v rows=%d, want full=true rows=%d", reusedFull, len(reusedBatch), totalBatch+1)
	}

	// Images: test full read, idle incremental outside the 60s lookback window,
	// same-timestamp update on a smaller id, lagging-clock update (10s behind
	// watermark), and insert with backdated updated_at.
	oldTS := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	imgOld := Image{ImageRef: "inc:old", OfflineBlobPath: "old.tar", OfflineBlobSHA256: digestA, OfflineBlobBytes: 5, UpdatedAt: oldTS}
	baseTS := time.Now().UTC().Truncate(time.Second)
	img1 := Image{ImageRef: "inc:1", OfflineBlobPath: "one.tar", OfflineBlobSHA256: digestA, OfflineBlobBytes: 10, UpdatedAt: baseTS}
	img2 := Image{ImageRef: "inc:2", OfflineBlobPath: "two.tar", OfflineBlobSHA256: digestA, OfflineBlobBytes: 12, UpdatedAt: baseTS}
	for _, img := range []*Image{&imgOld, &img1, &img2} {
		if err := st.db.Create(img).Error; err != nil {
			t.Fatal(err)
		}
	}
	imgs, imgWM, err := st.OfflineImageBlobRowsSince(ctx, MaterialTableWatermark{})
	if err != nil || len(imgs) != 3 {
		t.Fatalf("full images = %+v err=%v, want 3", imgs, err)
	}
	// Rows older than 60s before MaxUpdatedAt are skipped on incremental reads.
	idleImgs, _, err := st.OfflineImageBlobRowsSince(ctx, imgWM)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range idleImgs {
		if r.ID == imgOld.ID {
			t.Fatalf("incremental read returned row older than 60s lookback: %+v", r)
		}
	}

	// Same-timestamp update on img1 (id < imgWM.MaxUpdatedID) is caught.
	if err := st.db.Model(&Image{}).Where("id = ?", img1.ID).UpdateColumn("offline_blob_path", "one-same-ts.tar").Error; err != nil {
		t.Fatal(err)
	}
	sameTSDelta, _, err := st.OfflineImageBlobRowsSince(ctx, imgWM)
	if err != nil {
		t.Fatal(err)
	}
	sawSameTS := false
	for _, r := range sameTSDelta {
		if r.ID == img1.ID && r.OfflineBlobPath == "one-same-ts.tar" {
			sawSameTS = true
		}
	}
	if !sawSameTS {
		t.Fatalf("same-timestamp update on id=%d missed: %+v", img1.ID, sameTSDelta)
	}

	// Lagging-clock update (10s before wm.MaxUpdatedAt) on img1 + backdated insert img3.
	lagTS := baseTS.Add(-10 * time.Second)
	if err := st.db.Model(&Image{}).Where("id = ?", img1.ID).UpdateColumns(map[string]any{
		"offline_blob_path": "one-lag.tar", "offline_blob_sha256": digestB, "updated_at": lagTS,
	}).Error; err != nil {
		t.Fatal(err)
	}
	img3 := Image{
		ImageRef: "inc:3", OfflineBlobPath: "three.tar", OfflineBlobSHA256: digestB, OfflineBlobBytes: 20,
		UpdatedAt: time.Now().UTC().Add(-time.Hour),
	}
	if err := st.db.Create(&img3).Error; err != nil {
		t.Fatal(err)
	}
	deltaImgs, imgWM2, err := st.OfflineImageBlobRowsSince(ctx, imgWM)
	if err != nil {
		t.Fatal(err)
	}
	sawLag, sawNew := false, false
	for _, r := range deltaImgs {
		if r.ID == img1.ID && r.OfflineBlobPath == "one-lag.tar" {
			sawLag = true
		}
		if r.ID == img3.ID && r.OfflineBlobPath == "three.tar" {
			sawNew = true
		}
	}
	if !sawLag || !sawNew || imgWM2.MaxID != img3.ID {
		t.Fatalf("lag/backdated delta: sawLag=%v sawNew=%v wm=%+v delta=%+v", sawLag, sawNew, imgWM2, deltaImgs)
	}

	// Counts reflect live non-empty rows and drop immediately on delete.
	counts, err := st.MaterialTableCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Images != 4 || counts.BatchFiles != totalBatch+1 || counts.BatchFilesTotal != totalBatch+1 {
		t.Fatalf("counts = %+v, want Images=4 BatchFiles=%d", counts, totalBatch+1)
	}
	if err := st.db.Delete(&Image{}, img1.ID).Error; err != nil {
		t.Fatal(err)
	}
	countsAfterDelete, err := st.MaterialTableCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if countsAfterDelete.Images != 3 {
		t.Fatalf("counts after delete = %+v, want Images=3", countsAfterDelete)
	}

	// batch_result_segments: multi-page PK pagination, idle incremental (0),
	// new segment append, rowid reuse detection via anchor check, and delete count.
	const totalSegs = materialReadPageSize + 25
	segBatch := &Batch{
		ID: "batch_000000000000000000000099", Endpoint: "/v1/chat/completions",
		InputFileID: "file-000000000000000000000000", CompletionWindow: "24h",
		Status: BatchInProgress, Total: totalSegs + 1,
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	if err := st.InTenant(t2ID).CreateBatch(segBatch, nil); err != nil {
		t.Fatal(err)
	}
	segRows := make([]BatchResultSegment, 0, totalSegs)
	for i := range totalSegs {
		segRows = append(segRows, BatchResultSegment{BatchID: segBatch.ID, Seq: i, SHA256: digestA, Bytes: int64(i + 1)})
	}
	if err := uncheckedDB(st.db).CreateInBatches(&segRows, 200).Error; err != nil {
		t.Fatal(err)
	}
	gotSegs, segWM, segFull, err := st.BatchResultSegmentRowsSince(ctx, MaterialBatchWatermark{})
	if err != nil || !segFull || len(gotSegs) != totalSegs || segWM.MaxRowID == 0 || segWM.AnchorBatchID != segBatch.ID {
		t.Fatalf("full segments = %d (wm=%+v full=%v) err=%v, want %d", len(gotSegs), segWM, segFull, err, totalSegs)
	}
	idleSegs, segWM2, segFull, err := st.BatchResultSegmentRowsSince(ctx, segWM)
	if err != nil || segFull || len(idleSegs) != 0 || segWM2 != segWM {
		t.Fatalf("idle incremental segments = %d (wm=%+v full=%v) err=%v, want 0", len(idleSegs), segWM2, segFull, err)
	}
	if err := st.AppendBatchResultSegment(ctx, segBatch.ID, BatchResultSegment{SHA256: digestB, Bytes: 999}, totalSegs); err != nil {
		t.Fatal(err)
	}
	deltaSegs, segWM3, segFull, err := st.BatchResultSegmentRowsSince(ctx, segWM2)
	if err != nil || segFull || len(deltaSegs) != 1 || deltaSegs[0].Seq != totalSegs || segWM3.MaxRowID <= segWM2.MaxRowID {
		t.Fatalf("delta segments = %+v (wm=%+v full=%v) err=%v, want seq %d", deltaSegs, segWM3, segFull, err, totalSegs)
	}
	// Delete all segments of segBatch and append a new batch's segment reusing rowid=1.
	if err := uncheckedDB(st.db).Where("batch_id = ?", segBatch.ID).Delete(&BatchResultSegment{}).Error; err != nil {
		t.Fatal(err)
	}
	segBatch2 := &Batch{
		ID: "batch_000000000000000000000100", Endpoint: "/v1/chat/completions",
		InputFileID: "file-000000000000000000000000", CompletionWindow: "24h",
		Status: BatchInProgress, Total: 2,
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	if err := st.InTenant(t2ID).CreateBatch(segBatch2, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendBatchResultSegment(ctx, segBatch2.ID, BatchResultSegment{SHA256: digestB, Bytes: 77}, 0); err != nil {
		t.Fatal(err)
	}
	reusedSegs, reusedSegWM, reusedSegFull, err := st.BatchResultSegmentRowsSince(ctx, segWM3)
	if err != nil || !reusedSegFull || len(reusedSegs) != 1 || reusedSegs[0].BatchID != segBatch2.ID || reusedSegWM.AnchorBatchID != segBatch2.ID {
		t.Fatalf("rowid-reuse segments = %+v (wm=%+v full=%v) err=%v, want full refresh with %s", reusedSegs, reusedSegWM, reusedSegFull, err, segBatch2.ID)
	}

	// Canceled context fails cleanly.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.MaterialTableCounts(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled counts err = %v, want context.Canceled", err)
	}
	if _, _, _, err := st.BatchFileRowsSince(canceled, MaterialBatchWatermark{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled batch read err = %v, want context.Canceled", err)
	}
}
