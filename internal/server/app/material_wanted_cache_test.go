//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func openWantedCacheTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, root
}

func assertWantedEquivalent(t *testing.T, label string, got, want materialWanted) {
	t.Helper()
	if !slices.Equal(got.Items, want.Items) {
		t.Fatalf("%s: Items mismatch\n got %+v\nwant %+v", label, got.Items, want.Items)
	}
	if !reflect.DeepEqual(got.Faults, want.Faults) {
		t.Fatalf("%s: Faults mismatch\n got %+v\nwant %+v", label, got.Faults, want.Faults)
	}
	if !reflect.DeepEqual(got.Gaps, want.Gaps) {
		t.Fatalf("%s: Gaps mismatch\n got %+v\nwant %+v", label, got.Gaps, want.Gaps)
	}
	if !slices.Equal(got.Named, want.Named) {
		t.Fatalf("%s: Named mismatch\n got %+v\nwant %+v", label, got.Named, want.Named)
	}
	if !slices.Equal(got.UnmanagedTokenizerRuns, want.UnmanagedTokenizerRuns) {
		t.Fatalf("%s: UnmanagedTokenizerRuns mismatch\n got %+v\nwant %+v", label, got.UnmanagedTokenizerRuns, want.UnmanagedTokenizerRuns)
	}
}

func deriveFullWantedForTest(t *testing.T, ctx context.Context, st *store.Store) materialWanted {
	t.Helper()
	var full materialWanted
	if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		full, err = materialWantedAt(ctx, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return full
}

// GWKS-1164. Completion derives the wanted set once and reuses its watermarks
// across sweep without re-deriving every table a second time during deletion,
// while still catching any row committed between completion and sweep via the
// delta check (ADR 0148 decision 4).
func TestMaterialWantedCacheReusesDerivationAcrossCompletionAndSweep(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	hex := func(c string) string { return strings.Repeat(c, 64) }

	wantedKey := f.image(t, "kept.tar", []byte("kept image bytes"))
	f.writeConsumer(t, "kept.tar", f.content[wantedKey])

	writeOld := func(rel, body string) string {
		t.Helper()
		full := filepath.Join(f.root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(full, old, old); err != nil {
			t.Fatal(err)
		}
		return full
	}
	staleFile := writeOld("images/"+hex("a")+".tar", "unreferenced image")
	racedBody := "committed between completion and sweep"
	racedDigest := materialTestDigest([]byte(racedBody))
	racedFile := writeOld("images/"+racedDigest+".tar", racedBody)
	racedSegDigest := materialTestDigest([]byte("raced batch result segment"))
	racedSegFile := writeOld("batch-files/"+batch.SegmentFileName(racedSegDigest), "raced batch result segment")
	racedBatch := &store.Batch{
		ID: "batch_000000000000000000001164", Endpoint: "/v1/chat/completions",
		InputFileID: "file-000000000000000000001164", CompletionWindow: "24h",
		Status: store.BatchInProgress, Total: 2,
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	if err := f.st.InTenant(store.DefaultTenantID).CreateBatch(racedBatch, nil); err != nil {
		t.Fatal(err)
	}

	a := &App{cfg: Config{DataDir: f.root}, store: f.st}
	comp := a.currentMaterialCompletion()
	comp.SetInterval(30 * time.Second)

	// Pass 1: full read + first sighting (no deletions, no delta check needed).
	a.completeMaterialsLogged(ctx, nil, completionSelf)
	st1 := comp.WantedCache().SnapshotStats()
	if st1.FullReads != 1 || st1.IncrementalReads != 0 || st1.DeltaChecks != 0 {
		t.Fatalf("after pass 1: stats = %+v, want FullReads=1 IncrementalReads=0 DeltaChecks=0", st1)
	}
	if _, err := os.Lstat(staleFile); err != nil {
		t.Fatalf("stale file removed on first sighting: %v", err)
	}

	// Pass 2: incremental read (NOT a second full read!) + sweep removes staleFile
	// using a delta check (NOT a full re-derivation!).
	res2, err := comp.CompleteMaterials(ctx, materialCompletionIO{DataDir: f.root, St: f.st.MaterialRepo(), Self: completionSelf})
	if err != nil {
		t.Fatal(err)
	}
	// Commit a row for racedFile and a batch result segment AFTER completeMaterials and BEFORE sweepMaterials!
	if err := f.st.DB().Create(&store.Image{
		ImageRef:          "raced:image",
		OfflineBlobPath:   racedDigest + ".tar",
		OfflineBlobSHA256: racedDigest,
		OfflineBlobBytes:  int64(len(racedBody)),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.st.AppendBatchResultSegment(ctx, racedBatch.ID, store.BatchResultSegment{SHA256: racedSegDigest, Bytes: 26}, 0); err != nil {
		t.Fatal(err)
	}
	removed, err := comp.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, res2.Wanted, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"images/" + hex("a") + ".tar"}) {
		t.Fatalf("removed = %v, want only stale image", removed)
	}
	if _, err := os.Lstat(staleFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file still present: %v", err)
	}
	if _, err := os.Lstat(racedFile); err != nil {
		t.Fatalf("file committed between completion and sweep was removed: %v", err)
	}
	if _, err := os.Lstat(racedSegFile); err != nil {
		t.Fatalf("batch result segment committed between completion and sweep was removed: %v", err)
	}
	st2 := comp.WantedCache().SnapshotStats()
	if st2.FullReads != 1 || st2.IncrementalReads != 1 || st2.DeltaChecks != 1 {
		t.Fatalf("after pass 2 + sweep: stats = %+v, want FullReads=1 IncrementalReads=1 DeltaChecks=1", st2)
	}
}

// GWKS-1164. Incremental derivation produces the exact same wanted set (items,
// faults, gaps, named paths, unmanaged tokenizer runs) as full derivation
// across inserts, updates, column clears, deletes, multi-tenant rows, legacy
// batch digest takeovers, and tokenizer holder arrivals.
func TestMaterialWantedCacheMatchesFullDerivationAcrossMutations(t *testing.T) {
	st, root := openWantedCacheTestStore(t)
	ctx := t.Context()
	db := st.DB().WithContext(ctx)
	digest := func(c string) string { return strings.Repeat(c, 64) }

	tenant2Created, err := st.CreateTenant(ctx, store.NewTenant{Slug: "t2-wanted", Name: "Tenant 2"}, func() *store.TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	tenant2 := tenant2Created.Tenant

	var comp materialCompletion
	check := func(label string) materialWanted {
		t.Helper()
		got, err := comp.DeriveWanted(ctx, st.MaterialRepo(), nil)
		if err != nil {
			t.Fatalf("%s: deriveWanted: %v", label, err)
		}
		want := deriveFullWantedForTest(t, ctx, st)
		assertWantedEquivalent(t, label, got, want)
		return got
	}

	// Step 1: Initial seed covering all 6 data classes, faults, gaps, and multi-tenant rows.
	img1 := store.Image{ImageRef: "eq:img1", OfflineBlobPath: "img1.tar", OfflineBlobSHA256: digest("1"), OfflineBlobBytes: 11}
	imgFaulty := store.Image{ImageRef: "eq:faulty", OfflineBlobPath: "faulty.tar", OfflineBlobSHA256: "short", OfflineBlobBytes: 3}
	catModel := store.InferenceModel{ModelID: "org/m1", Source: "user", PackageDigest: digest("2")}
	catSpec := store.InferenceSpecRow{ModelID: 1, Source: "user", Name: "s1", PackageDigest: digest("3"), Image: "img", WeightSources: "[]", GPUs: "{}"}
	logo1 := store.Model{Source: "modelscope", SourceID: "org/logo1", Revision: "main", Name: "l1", LogoPath: digest("4") + ".png"}
	runGap := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "gap", LoadOrigin: "server", TokenizerRef: "artifact://tokenizer-" + digest("5")[:16] + ".json", State: "completed"}
	runUnmanaged := store.BenchmarkRun{TenantID: tenant2.ID, Name: "unmanaged", LoadOrigin: "server", TokenizerRef: "/custom/tok.json", State: "completed"}
	for _, row := range []any{&img1, &imgFaulty, &catModel, &logo1, &runGap, &runUnmanaged} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	catSpec.ModelID = catModel.ID
	if err := db.Create(&catSpec).Error; err != nil {
		t.Fatal(err)
	}
	dep1 := store.Deployment{
		TenantID:                 tenant2.ID,
		OwnerAccountID:           1,
		Name:                     "dep-t2",
		CatalogSelectionSnapshot: `{"runtime_assets":[{"package_digest":"` + digest("6") + `"}]}`,
	}
	if err := db.Create(&dep1).Error; err != nil {
		t.Fatal(err)
	}
	inst1 := store.Instance{
		TenantID:         tenant2.ID,
		UUID:             "inst-t2-1",
		DeploymentID:     dep1.ID,
		DesiredStateJSON: `{"launch":{"runtime_assets":[{"package_digest":"` + digest("7") + `"}]}}`,
	}
	if err := db.Create(&inst1).Error; err != nil {
		t.Fatal(err)
	}
	detailName := fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", runGap.ID, digest("8"))
	pt1 := store.BenchmarkPoint{RunID: runGap.ID, Seq: 1, DetailPath: detailName}
	if err := db.Create(&pt1).Error; err != nil {
		t.Fatal(err)
	}
	bf1 := store.BatchFile{ID: "file-000000000000000000000001", TenantID: store.DefaultTenantID, Purpose: store.BatchFilePurposeInput, Filename: "a.jsonl", Bytes: 10, SHA256: digest("9")}
	bfLegacy := store.BatchFile{ID: "file-000000000000000000000002", TenantID: tenant2.ID, Purpose: store.BatchFilePurposeInput, Filename: "legacy.jsonl", Bytes: 20, SHA256: ""}
	for _, bf := range []*store.BatchFile{&bf1, &bfLegacy} {
		if err := db.Create(bf).Error; err != nil {
			t.Fatal(err)
		}
	}
	segBatch := &store.Batch{
		ID: "batch_000000000000000000000201", Endpoint: "/v1/chat/completions",
		InputFileID: bf1.ID, CompletionWindow: "24h", Status: store.BatchInProgress, Total: 3,
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	badSegBatch := &store.Batch{
		ID: "batch_000000000000000000000202", Endpoint: "/v1/chat/completions",
		InputFileID: bf1.ID, CompletionWindow: "24h", Status: store.BatchInProgress, Total: 1,
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	for _, b := range []*store.Batch{segBatch, badSegBatch} {
		if err := st.InTenant(tenant2.ID).CreateBatch(b, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AppendBatchResultSegment(ctx, segBatch.ID, store.BatchResultSegment{SHA256: digest("d"), Bytes: 64}, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&store.BatchResultSegment{BatchID: badSegBatch.ID, Seq: 0, SHA256: "bad-digest", Bytes: 5}).Error; err != nil {
		t.Fatal(err)
	}

	got1 := check("initial full")
	if len(got1.Gaps) != 1 || len(got1.Named) != 1 || len(got1.UnmanagedTokenizerRuns) != 1 {
		t.Fatalf("initial derivation gaps=%v named=%v unmanaged=%v", got1.Gaps, got1.Named, got1.UnmanagedTokenizerRuns)
	}

	// Step 2: Insert new rows across tenants + resolve the previously unresolved tokenizer gap.
	tokDigest := digest("5")[:16] + strings.Repeat("0", 48)
	if err := db.Create(&store.MaterialReplica{
		Digest: tokDigest, MemberID: 1, Path: filepath.Join(root, "material-replicas", tokDigest[:2], tokDigest),
	}).Error; err != nil {
		t.Fatal(err)
	}
	bf2 := store.BatchFile{ID: "file-000000000000000000000003", TenantID: tenant2.ID, Purpose: store.BatchFilePurposeInput, Filename: "b.jsonl", Bytes: 30, SHA256: digest("a")}
	if err := db.Create(&bf2).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.AppendBatchResultSegment(ctx, segBatch.ID, store.BatchResultSegment{SHA256: digest("e"), Bytes: 128}, 1); err != nil {
		t.Fatal(err)
	}
	got2 := check("insert + tokenizer resolved")
	if len(got2.Gaps) != 0 {
		t.Fatalf("expected tokenizer gap to resolve incrementally, got gaps=%+v", got2.Gaps)
	}

	// Step 3: Update existing row (advance updated_at) + legacy batch digest takeover.
	later := time.Now().UTC().Add(time.Second)
	if err := db.Model(&store.Image{}).Where("id = ?", img1.ID).Updates(map[string]any{
		"offline_blob_path":   "img1-v2.tar",
		"offline_blob_sha256": digest("b"),
		"updated_at":          later,
	}).Error; err != nil {
		t.Fatal(err)
	}
	won, err := st.TakeOverBatchFileDigest(ctx, bfLegacy.ID, digest("c"))
	if err != nil || !won {
		t.Fatalf("TakeOverBatchFileDigest: won=%v err=%v", won, err)
	}
	check("update + legacy batch takeover")

	// Step 4: Clear a material column on an existing row + delete rows across tables.
	if err := db.Model(&store.Model{}).Where("id = ?", logo1.ID).Update("logo_path", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&store.Deployment{}, dep1.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&store.BatchFile{}, "id = ?", bf1.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("batch_id = ?", segBatch.ID).Delete(&store.BatchResultSegment{}).Error; err != nil {
		t.Fatal(err)
	}
	check("clear column + deletes")

	// Step 5: Delete remaining rows so tables transition to empty cleanly.
	if err := db.Where("1 = 1").Delete(&store.Image{}).Error; err != nil {
		t.Fatal(err)
	}
	check("empty images table")

	stats := comp.WantedCache().SnapshotStats()
	if stats.FullReads != 1 || stats.IncrementalReads != 4 {
		t.Fatalf("stats = %+v, want FullReads=1 IncrementalReads=4", stats)
	}
}

// GWKS-1164. Full reads run periodically at most once every 12 full syncs,
// immediately after a leader change, and after any transient derivation failure
// or timeout; a failed derivation never corrupts the cached wanted set or
// triggers cleanup of valid files (ADR 0148 decision 4).
func TestMaterialWantedCachePeriodicFullReadLeaderChangeAndTransientFailure(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()

	validKey := f.image(t, "valid.tar", []byte("valid image bytes"))
	f.writeConsumer(t, "valid.tar", f.content[validKey])
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(f.consumer("valid.tar"), old, old); err != nil {
		t.Fatal(err)
	}

	var leader atomic.Uint64
	leader.Store(1)
	var comp materialCompletion
	comp.SetInterval(30 * time.Second)
	comp.WantedCache().SetLeaderHook(func(context.Context) (uint64, bool) {
		return leader.Load(), false
	})

	// Pass 1: initial full read.
	if _, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil); err != nil {
		t.Fatal(err)
	}
	// Passes 2..13: 12 incremental reads (no second full read yet).
	for i := range materialWantedFullReadEvery {
		if _, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil); err != nil {
			t.Fatalf("incremental pass %d: %v", i+1, err)
		}
	}
	st := comp.WantedCache().SnapshotStats()
	if st.FullReads != 1 || st.IncrementalReads != materialWantedFullReadEvery {
		t.Fatalf("before periodic full read: stats = %+v, want FullReads=1 IncrementalReads=%d", st, materialWantedFullReadEvery)
	}

	// Pass 14: periodic full read triggers automatically.
	if _, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil); err != nil {
		t.Fatal(err)
	}
	st = comp.WantedCache().SnapshotStats()
	if st.FullReads != 2 {
		t.Fatalf("after 12 incremental passes: stats = %+v, want FullReads=2", st)
	}

	// Leader change forces a full read on the very next pass.
	leader.Store(2)
	if _, err := comp.DeriveWanted(ctx, f.st.MaterialRepo(), nil); err != nil {
		t.Fatal(err)
	}
	st = comp.WantedCache().SnapshotStats()
	if st.FullReads != 3 {
		t.Fatalf("after leader change: stats = %+v, want FullReads=3", st)
	}

	// Transient timeout/failure: preserves last wanted set, does NOT delete valid
	// files, and marks the cache so recovery runs a full read next pass.
	expiredCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	a := &App{cfg: Config{DataDir: f.root}, store: f.st}
	a.materials.Completion.SetInterval(30 * time.Second)
	a.materials.Completion.WantedCache().SetLeaderHook(func(context.Context) (uint64, bool) {
		return leader.Load(), false
	})
	// Seed App's completion with a valid derivation first.
	a.completeMaterialsLogged(ctx, nil, completionSelf)
	beforeFail, ok := a.materials.Completion.Last()
	if !ok || len(beforeFail.Items) != 1 {
		t.Fatalf("initial last wanted = %+v (%v), want 1 item", beforeFail, ok)
	}
	// Now simulate transient timeout across multiple rounds.
	for range 3 {
		a.completeMaterialsLogged(expiredCtx, nil, completionSelf)
	}
	afterFail, ok := a.materials.Completion.Last()
	if !ok || !slices.Equal(afterFail.Items, beforeFail.Items) {
		t.Fatalf("last wanted corrupted after timeout: %+v (%v)", afterFail, ok)
	}
	if _, err := os.Lstat(f.consumer("valid.tar")); err != nil {
		t.Fatalf("valid file removed during timed-out derivations: %v", err)
	}
	// Once transient timeout clears, next pass recovers via full read cleanly.
	a.completeMaterialsLogged(ctx, nil, completionSelf)
	recoveredStats := a.materials.Completion.WantedCache().SnapshotStats()
	if recoveredStats.FullReads != 2 {
		t.Fatalf("after recovery from transient failure: stats = %+v, want FullReads=2", recoveredStats)
	}
}

// partialFailingIncrementalSource wraps a real store and injects a failure on
// one specific table read to verify mid-derivation partial failures never
// corrupt cached state or trigger cleanup.
type partialFailingIncrementalSource struct {
	materialIncrementalWantedSource
	failBatch bool
	err       error
}

func (p partialFailingIncrementalSource) BatchFileRowsSince(ctx context.Context, wm store.MaterialBatchWatermark) ([]store.MaterialBatchFileRow, store.MaterialBatchWatermark, bool, error) {
	if p.failBatch {
		return nil, store.MaterialBatchWatermark{}, false, p.err
	}
	return p.materialIncrementalWantedSource.BatchFileRowsSince(ctx, wm)
}

// GWKS-1164. A transient failure on one table mid-derivation leaves the cache
// untouched (never commits a partial wanted set), forces a full read on the
// next healthy pass, and does not prevent subsequent recovery.
func TestMaterialWantedCachePartialMidDerivationFailureRecoversCleanly(t *testing.T) {
	st, _ := openWantedCacheTestStore(t)
	ctx := t.Context()
	digest := func(c string) string { return strings.Repeat(c, 64) }

	if err := st.DB().Create(&store.Image{
		ImageRef: "partial:1", OfflineBlobPath: "p1.tar", OfflineBlobSHA256: digest("1"), OfflineBlobBytes: 10,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{
		ID: "file-000000000000000000000101", Purpose: store.BatchFilePurposeInput, Filename: "a.jsonl", Bytes: 5, SHA256: digest("2"),
	}); err != nil {
		t.Fatal(err)
	}

	var cache materialWantedCache
	var initial materialWanted
	if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		initial, err = cache.Derive(ctx, store.WrapMaterialReadTx(tx), 1, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(initial.Items) != 2 {
		t.Fatalf("initial items = %d, want 2", len(initial.Items))
	}

	// Add a new image row, then fail mid-derivation when reading batch_files.
	if err := st.DB().Create(&store.Image{
		ImageRef: "partial:2", OfflineBlobPath: "p2.tar", OfflineBlobSHA256: digest("3"), OfflineBlobBytes: 20,
	}).Error; err != nil {
		t.Fatal(err)
	}
	broken := errors.New("chunk read timeout")
	err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		_, err := cache.Derive(ctx, partialFailingIncrementalSource{materialIncrementalWantedSource: store.WrapMaterialReadTx(tx), failBatch: true, err: broken}, 1, false)
		return err
	})
	if !errors.Is(err, broken) {
		t.Fatalf("partial failure err = %v, want %v", err, broken)
	}

	// Next healthy pass must run a full read (FullReads: 1 -> 2) and see all 3 items.
	var recovered materialWanted
	if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		recovered, err = cache.Derive(ctx, store.WrapMaterialReadTx(tx), 1, false)
		return err
	}); err != nil {
		t.Fatalf("recovery derive failed: %v", err)
	}
	if len(recovered.Items) != 3 {
		t.Fatalf("recovered items = %d, want 3", len(recovered.Items))
	}
	stats := cache.SnapshotStats()
	if stats.FullReads != 2 {
		t.Fatalf("after partial failure recovery: stats = %+v, want FullReads=2", stats)
	}
	assertWantedEquivalent(t, "recovered vs full", recovered, deriveFullWantedForTest(t, ctx, st))
}

// GWKS-1164. Holder opening populates the incremental cache so the first
// completion pass that follows runs incrementally instead of full-reading
// every table a second time.
func TestMaterialHoldersOpenSharesWantedCacheWithCompletion(t *testing.T) {
	f := newCopySweepFixture(t)
	ctx := t.Context()
	f.receiver.SetHolders(new(materialHolders))
	a := &App{cfg: Config{DataDir: f.data}, store: f.st}
	a.materials.Holders.Store(f.receiver.Holders())
	f.receiver.Holders().ObserveMembers([]store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}})

	if err := a.openMaterialHolders(ctx, f.bundle, 1); err != nil {
		t.Fatalf("openMaterialHolders: %v", err)
	}
	st1 := a.materials.Completion.WantedCache().SnapshotStats()
	if st1.FullReads != 1 || st1.IncrementalReads != 0 {
		t.Fatalf("after openMaterialHolders: stats = %+v, want FullReads=1 IncrementalReads=0", st1)
	}

	a.completeMaterialsLogged(ctx, f.bundle, 1)
	st2 := a.materials.Completion.WantedCache().SnapshotStats()
	if st2.FullReads != 1 || st2.IncrementalReads != 1 {
		t.Fatalf("after first completion following open: stats = %+v, want FullReads=1 IncrementalReads=1", st2)
	}
}
