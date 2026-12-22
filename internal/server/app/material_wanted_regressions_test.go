//go:build linux && dqlite

package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1164 regression: SQLite reuses the highest rowid on non-AUTOINCREMENT
// tables after FinishBatch deletes the previous batch's segments. Both
// incremental derivation and sweep delta re-checks must detect rowid reuse via
// the rowid anchor check and never miss or delete the replacement segment.
func TestMaterialWantedRowidReuseOnBatchResultSegments(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	newBatch := func(id string) *store.Batch {
		b := &store.Batch{
			ID: id, Endpoint: "/v1/chat/completions",
			InputFileID: "file-000000000000000000003001", CompletionWindow: "24h",
			Status: store.BatchInProgress, Total: 2,
			CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
		}
		if err := f.st.InTenant(store.DefaultTenantID).CreateBatch(b, nil); err != nil {
			t.Fatal(err)
		}
		return b
	}

	batchA := newBatch("batch_000000000000000000003001")
	segA := materialTestDigest([]byte("segment A at rowid 1"))
	if err := f.st.AppendBatchResultSegment(ctx, batchA.ID, store.BatchResultSegment{SHA256: segA, Bytes: 20}, 0); err != nil {
		t.Fatal(err)
	}

	var comp materialCompletion
	comp.SetInterval(30 * time.Second)
	if _, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil); err != nil {
		t.Fatal(err)
	}

	// Finish batch A (deleting rowid=1) and append batch B's segment (reusing rowid=1).
	if err := f.st.FinishBatch(batchA.ID, store.BatchFinish{Status: store.BatchCompleted, At: now}); err != nil {
		t.Fatal(err)
	}
	batchB := newBatch("batch_000000000000000000003002")
	segB := materialTestDigest([]byte("segment B reusing rowid 1"))
	if err := f.st.AppendBatchResultSegment(ctx, batchB.ID, store.BatchResultSegment{SHA256: segB, Bytes: 25}, 0); err != nil {
		t.Fatal(err)
	}

	// 1. Incremental derivation must detect rowid=1 reuse and match full derivation.
	wInc, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	assertWantedEquivalent(t, "rowid reuse incremental derivation", wInc, deriveFullWantedForTest(t, ctx, f.st))

	// 2. Sweep delta re-check must also detect rowid=1 reuse between completion and sweep.
	segCBody := "segment C reusing rowid 1 between completion and sweep"
	segC := materialTestDigest([]byte(segCBody))
	segCFile := filepath.Join(f.root, batchFileDirectory, batch.SegmentFileName(segC))
	if err := os.MkdirAll(filepath.Dir(segCFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(segCFile, []byte(segCBody), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(segCFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	// First sighting of segC on disk.
	if removed, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, wInc, time.Now(), nil); err != nil || len(removed) != 0 {
		t.Fatalf("first sweep: removed=%v err=%v", removed, err)
	}
	// Second derivation (still only batch B at rowid=1).
	w2, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Between derivation and sweep: finish batch B (deleting rowid=1) and append segC (reusing rowid=1!).
	if err := f.st.FinishBatch(batchB.ID, store.BatchFinish{Status: store.BatchCompleted, At: now}); err != nil {
		t.Fatal(err)
	}
	batchC := newBatch("batch_000000000000000000003003")
	if err := f.st.AppendBatchResultSegment(ctx, batchC.ID, store.BatchResultSegment{SHA256: segC, Bytes: int64(len(segCBody))}, 0); err != nil {
		t.Fatal(err)
	}
	removed, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, w2, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Fatalf("sweep removed %v despite rowid-reusing segment C committed before sweep", removed)
	}
	if _, err := os.Lstat(segCFile); err != nil {
		t.Fatalf("segment C file removed during sweep delta re-check: %v", err)
	}
}

// GWKS-1164 regression: in-place TakeOverBatchFileDigest updates an existing
// batch_files row from sha256=” to sha256=<digest> without changing rowid.
// Both incremental derivation and sweep delta re-checks must detect the
// zero-digest count change and keep/include the taken-over file.
func TestMaterialWantedInPlaceTakeOverBatchFileDigest(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()
	db := f.st.DB().WithContext(ctx)

	normalBody := "normal batch file"
	normalDigest := f.put(t, normalBody)
	if err := db.Create(&store.BatchFile{
		ID: "file-000000000000000000004001", TenantID: store.DefaultTenantID,
		Purpose: store.BatchFilePurposeInput, Filename: "normal.jsonl",
		Bytes: int64(len(normalBody)), SHA256: normalDigest,
	}).Error; err != nil {
		t.Fatal(err)
	}
	legacy1Body := "legacy batch file 1"
	legacy1Digest := materialTestDigest([]byte(legacy1Body))
	legacy2Body := "legacy batch file 2 taken over before sweep"
	legacy2Digest := f.put(t, legacy2Body)
	for _, bf := range []*store.BatchFile{
		{ID: "file-000000000000000000004002", TenantID: store.DefaultTenantID, Purpose: store.BatchFilePurposeInput, Filename: "leg1.jsonl", Bytes: int64(len(legacy1Body)), SHA256: ""},
		{ID: "file-000000000000000000004003", TenantID: store.DefaultTenantID, Purpose: store.BatchFilePurposeInput, Filename: "leg2.jsonl", Bytes: int64(len(legacy2Body)), SHA256: ""},
	} {
		if err := db.Create(bf).Error; err != nil {
			t.Fatal(err)
		}
	}

	var comp materialCompletion
	comp.SetInterval(30 * time.Second)
	f.receiver.Holders().SetInterval(10 * time.Minute)
	f.receiver.Holders().RecordHeld(legacy2Digest, time.Now().Add(-time.Hour))
	copies := materials.NewCopySweep(f.receiver.Holders(), f.bundle.info.ClusterID, 1)

	w1, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// First sighting of legacy2 canonical copy (marked data candidate via recordHeld).
	if _, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, w1, time.Now(), copies); err != nil {
		t.Fatal(err)
	}

	// 1. In-place TakeOverBatchFileDigest on legacy1 + simultaneous deletion of normal
	// keeps BatchFiles count unchanged (1 -> 1) while ZeroDigestCount drops (2 -> 1)!
	if err := db.Delete(&store.BatchFile{}, "id = ?", "file-000000000000000000004001").Error; err != nil {
		t.Fatal(err)
	}
	won, err := f.st.TakeOverBatchFileDigest(ctx, "file-000000000000000000004002", legacy1Digest)
	if err != nil || !won {
		t.Fatalf("TakeOverBatchFileDigest legacy1: won=%v err=%v", won, err)
	}
	w2, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	assertWantedEquivalent(t, "in-place takeover incremental derivation", w2, deriveFullWantedForTest(t, ctx, f.st))

	// 2. In-place TakeOverBatchFileDigest on legacy2 AFTER derivation and BEFORE sweep!
	won, err = f.st.TakeOverBatchFileDigest(ctx, "file-000000000000000000004003", legacy2Digest)
	if err != nil || !won {
		t.Fatalf("TakeOverBatchFileDigest legacy2: won=%v err=%v", won, err)
	}
	if _, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.data, w2, time.Now().Add(time.Minute), copies); err != nil {
		t.Fatal(err)
	}
	if copied, indexed := f.has(legacy2Digest); !copied || !indexed {
		t.Fatalf("taken-over legacy2 canonical copy was removed during sweep: copied=%v indexed=%v", copied, indexed)
	}
}

// GWKS-1164 regression: same-timestamp updates on rows with id <= wm.MaxUpdatedID
// and lagging-member updates with updated_at up to 60s before wm.MaxUpdatedAt
// must be caught by both incremental derivation and sweep delta re-checks.
func TestMaterialWantedSameTimestampAndClockSkewUpdates(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	db := f.st.DB().WithContext(ctx)

	baseTS := time.Now().UTC().Truncate(time.Second)
	d1 := strings.Repeat("1", 64)
	d2 := strings.Repeat("2", 64)
	img1 := store.Image{ImageRef: "skew:1", OfflineBlobPath: d1 + ".tar", OfflineBlobSHA256: d1, OfflineBlobBytes: 10, UpdatedAt: baseTS}
	img2 := store.Image{ImageRef: "skew:2", OfflineBlobPath: d2 + ".tar", OfflineBlobSHA256: d2, OfflineBlobBytes: 20, UpdatedAt: baseTS}
	for _, img := range []*store.Image{&img1, &img2} {
		if err := db.Create(img).Error; err != nil {
			t.Fatal(err)
		}
	}

	var comp materialCompletion
	comp.SetInterval(30 * time.Second)
	if _, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil); err != nil {
		t.Fatal(err)
	}

	// 1. Same-timestamp update on img1 (id=1 < wm.MaxUpdatedID=2).
	d3 := strings.Repeat("3", 64)
	if err := db.Model(&store.Image{}).Where("id = ?", img1.ID).UpdateColumns(map[string]any{
		"offline_blob_path":   d3 + ".tar",
		"offline_blob_sha256": d3,
	}).Error; err != nil {
		t.Fatal(err)
	}
	wSame, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	assertWantedEquivalent(t, "same-timestamp tie incremental derivation", wSame, deriveFullWantedForTest(t, ctx, f.st))

	// 2. Lagging-clock update (10s before baseTS) on img1.
	d4 := strings.Repeat("4", 64)
	if err := db.Model(&store.Image{}).Where("id = ?", img1.ID).UpdateColumns(map[string]any{
		"offline_blob_path":   d4 + ".tar",
		"offline_blob_sha256": d4,
		"updated_at":          baseTS.Add(-10 * time.Second),
	}).Error; err != nil {
		t.Fatal(err)
	}
	wLag, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	assertWantedEquivalent(t, "lagging-clock incremental derivation", wLag, deriveFullWantedForTest(t, ctx, f.st))

	// 3. Sweep delta re-check catches both same-timestamp and lagging-clock updates
	// committed between derivation and sweep.
	writeOld := func(digest string) string {
		p := filepath.Join(f.root, "images", digest+".tar")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	d5, d6 := strings.Repeat("5", 64), strings.Repeat("6", 64)
	sameFile := writeOld(d5)
	lagFile := writeOld(d6)

	// First sighting.
	if removed, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, wLag, time.Now(), nil); err != nil || len(removed) != 0 {
		t.Fatalf("first sweep: removed=%v err=%v", removed, err)
	}
	wBeforeSweep, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Commit same-timestamp update on img2 and lagging-clock update on img1 BEFORE sweep.
	if err := db.Model(&store.Image{}).Where("id = ?", img2.ID).UpdateColumns(map[string]any{
		"offline_blob_path":   d5 + ".tar",
		"offline_blob_sha256": d5,
		"updated_at":          baseTS,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&store.Image{}).Where("id = ?", img1.ID).UpdateColumns(map[string]any{
		"offline_blob_path":   d6 + ".tar",
		"offline_blob_sha256": d6,
		"updated_at":          baseTS.Add(-10 * time.Second),
	}).Error; err != nil {
		t.Fatal(err)
	}
	removed, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, wBeforeSweep, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Fatalf("sweep removed %v despite same-ts and lagging-clock updates before sweep", removed)
	}
	for _, p := range []string{sameFile, lagFile} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("updated image file %s was removed by sweep: %v", p, err)
		}
	}
}

// GWKS-1164 regression: an un-timestamped backfill that sets a material column
// on an older existing row (updated_at outside the 60s lookback window) while
// the table already holds a recent high-water row must not be masked by the
// lookback re-returning that already-cached high-water row during sweep delta
// re-checks.
func TestMaterialWantedUntimestampedBackfillDuringSweep(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	db := f.st.DB().WithContext(ctx)

	now := time.Now().UTC().Truncate(time.Second)
	oldTS := now.Add(-10 * time.Minute)
	dHigh := strings.Repeat("a", 64)
	dBackfill := strings.Repeat("b", 64)

	// Older row with empty offline_blob_path and updated_at 10 minutes ago,
	// plus a recent high-water row whose updated_at is re-returned by the 60s
	// lookback window.
	older := store.Image{ImageRef: "backfill:older", UpdatedAt: oldTS}
	recent := store.Image{
		ImageRef: "backfill:recent", OfflineBlobPath: dHigh + ".tar",
		OfflineBlobSHA256: dHigh, OfflineBlobBytes: 10, UpdatedAt: now,
	}
	for _, img := range []*store.Image{&older, &recent} {
		if err := db.Create(img).Error; err != nil {
			t.Fatal(err)
		}
	}

	backfillFile := filepath.Join(f.root, "images", dBackfill+".tar")
	if err := os.MkdirAll(filepath.Dir(backfillFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backfillFile, []byte("backfilled payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldMtime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(backfillFile, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	var comp materialCompletion
	comp.SetInterval(30 * time.Second)
	w1, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// First sighting of backfillFile on disk.
	if removed, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, w1, time.Now(), nil); err != nil || len(removed) != 0 {
		t.Fatalf("first sweep: removed=%v err=%v", removed, err)
	}
	w2, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Between deriveWanted and sweepMaterials: backfill offline_blob_path on
	// the older row WITHOUT advancing updated_at (still 10m before now).
	if err := db.Model(&store.Image{}).Where("id = ?", older.ID).UpdateColumns(map[string]any{
		"offline_blob_path":   dBackfill + ".tar",
		"offline_blob_sha256": dBackfill,
		"offline_blob_bytes":  int64(len("backfilled payload")),
	}).Error; err != nil {
		t.Fatal(err)
	}

	removed, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, w2, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Fatalf("sweep removed %v despite un-timestamped backfill on older row", removed)
	}
	if _, err := os.Lstat(backfillFile); err != nil {
		t.Fatalf("backfilled image file was removed by sweep: %v", err)
	}
}
