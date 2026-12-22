//go:build linux && dqlite

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1164. On a large dataset (thousands of batch files, benchmark points,
// catalog specs, deployments, instances, models, images, plus thousands of
// non-material rows), initial keyset-paginated derivation finishes well within
// the snapshot timeout, subsequent incremental derivation + sweep deletion
// executes without a second full derivation, and results match full derivation.
func TestMaterialWantedCacheLargeClusterScale(t *testing.T) {
	st, root := openWantedCacheTestStore(t)
	ctx := t.Context()
	db := st.DB().WithContext(ctx)
	digest := func(i int) string { return fmt.Sprintf("%064x", i+1) }

	t2Created, err := st.CreateTenant(ctx, store.NewTenant{Slug: "scale-t2", Name: "Scale T2"}, func() *store.TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t3Created, err := st.CreateTenant(ctx, store.NewTenant{Slug: "scale-t3", Name: "Scale T3"}, func() *store.TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	tenants := []store.TenantID{store.DefaultTenantID, t2Created.Tenant.ID, t3Created.Tenant.ID}

	const (
		nBatchFiles  = 2500
		nBenchPoints = 1200
		nEmptyPoints = 1000
		nDeployments = 400
		nModels      = 300
		nEmptyModels = 500
		nImages      = 200
		nEmptyImages = 400
	)
	now := time.Now().UTC()

	batchRows := make([]store.BatchFile, 0, nBatchFiles)
	for i := range nBatchFiles {
		batchRows = append(batchRows, store.BatchFile{
			ID:        fmt.Sprintf("file-%024x", i+1),
			TenantID:  tenants[i%len(tenants)],
			Purpose:   store.BatchFilePurposeInput,
			Filename:  "batch.jsonl",
			Bytes:     int64(100 + i),
			SHA256:    digest(i),
			CreatedAt: now,
		})
	}
	if err := db.CreateInBatches(&batchRows, 250).Error; err != nil {
		t.Fatal(err)
	}

	run := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "scale-run", LoadOrigin: "server", State: "completed"}
	if err := db.Create(&run).Error; err != nil {
		t.Fatal(err)
	}
	points := make([]store.BenchmarkPoint, 0, nBenchPoints+nEmptyPoints)
	for i := range nBenchPoints {
		d := digest(10000 + i)
		points = append(points, store.BenchmarkPoint{
			RunID:      run.ID,
			Seq:        i + 1,
			DetailPath: fmt.Sprintf("run-%d-point-%d-%s.jsonl.gz", run.ID, i+1, d),
		})
	}
	for i := range nEmptyPoints {
		points = append(points, store.BenchmarkPoint{RunID: run.ID, Seq: nBenchPoints + i + 1})
	}
	if err := db.CreateInBatches(&points, 250).Error; err != nil {
		t.Fatal(err)
	}

	deps := make([]store.Deployment, 0, nDeployments)
	for i := range nDeployments {
		deps = append(deps, store.Deployment{
			TenantID:                 tenants[i%len(tenants)],
			OwnerAccountID:           1,
			Name:                     fmt.Sprintf("dep-%d", i),
			CatalogSelectionSnapshot: `{"runtime_assets":[{"package_digest":"` + digest(20000+(i%50)) + `"}]}`,
		})
	}
	if err := db.CreateInBatches(&deps, 200).Error; err != nil {
		t.Fatal(err)
	}

	models := make([]store.Model, 0, nModels+nEmptyModels)
	for i := range nModels {
		models = append(models, store.Model{
			Source: "modelscope", SourceID: fmt.Sprintf("org/m-%d", i), Revision: "main",
			Name: fmt.Sprintf("m-%d", i), LogoPath: digest(30000+i) + ".png",
		})
	}
	for i := range nEmptyModels {
		models = append(models, store.Model{
			Source: "modelscope", SourceID: fmt.Sprintf("org/empty-%d", i), Revision: "main",
			Name: fmt.Sprintf("empty-%d", i),
		})
	}
	if err := db.CreateInBatches(&models, 250).Error; err != nil {
		t.Fatal(err)
	}

	images := make([]store.Image, 0, nImages+nEmptyImages)
	for i := range nImages {
		d := digest(40000 + i)
		images = append(images, store.Image{
			ImageRef: fmt.Sprintf("scale/img:%d", i), OfflineBlobPath: d + ".tar",
			OfflineBlobSHA256: d, OfflineBlobBytes: 1024,
		})
	}
	for i := range nEmptyImages {
		images = append(images, store.Image{ImageRef: fmt.Sprintf("scale/empty:%d", i)})
	}
	if err := db.CreateInBatches(&images, 250).Error; err != nil {
		t.Fatal(err)
	}

	// Place one unreferenced old image on disk to exercise sweep deletion + delta re-check.
	stalePath := filepath.Join(root, "images", strings.Repeat("f", 64)+".tar")
	if err := os.MkdirAll(filepath.Dir(stalePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stalePath, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(stalePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	var comp materialCompletion
	comp.SetInterval(30 * time.Second)

	// 1. Initial full paginated derivation must complete well under the 10s snapshot budget.
	t0 := time.Now()
	w1, err := comp.DeriveWanted(ctx, st.MaterialRepo(), nil)
	fullDur := time.Since(t0)
	if err != nil {
		t.Fatalf("scale full derivation failed after %v: %v", fullDur, err)
	}
	wantCount := nBatchFiles + nBenchPoints + 50 + nModels + nImages
	if len(w1.Items) != wantCount {
		t.Fatalf("scale full wanted items = %d, want %d", len(w1.Items), wantCount)
	}
	if fullDur > 5*time.Second {
		t.Fatalf("scale full derivation took %v, want < 5s", fullDur)
	}
	// First sighting of stale file.
	if removed, err := comp.SweepMaterials(ctx, st.MaterialRepo(), root, w1, time.Now(), nil); err != nil || len(removed) != 0 {
		t.Fatalf("first scale sweep: removed=%v err=%v", removed, err)
	}

	// 2. Add 5 new batch files and run incremental derivation + sweep deletion.
	for i := range 5 {
		bf := store.BatchFile{
			ID:        fmt.Sprintf("file-ff%022x", i+1),
			TenantID:  tenants[i%len(tenants)],
			Purpose:   store.BatchFilePurposeInput,
			Filename:  "inc.jsonl",
			Bytes:     256,
			SHA256:    digest(90000 + i),
			CreatedAt: time.Now().UTC(),
		}
		if err := db.Create(&bf).Error; err != nil {
			t.Fatal(err)
		}
	}
	t1 := time.Now()
	w2, err := comp.DeriveWanted(ctx, st.MaterialRepo(), nil)
	incDur := time.Since(t1)
	if err != nil {
		t.Fatalf("scale incremental derivation failed after %v: %v", incDur, err)
	}
	if len(w2.Items) != wantCount+5 {
		t.Fatalf("scale incremental wanted items = %d, want %d", len(w2.Items), wantCount+5)
	}
	t2Sweep := time.Now()
	removed, err := comp.SweepMaterials(ctx, st.MaterialRepo(), root, w2, time.Now(), nil)
	sweepDur := time.Since(t2Sweep)
	if err != nil || len(removed) != 1 {
		t.Fatalf("second scale sweep: removed=%v err=%v", removed, err)
	}
	if incDur > 2*time.Second || sweepDur > 2*time.Second {
		t.Fatalf("scale incremental=%v sweep=%v, want both well under 2s", incDur, sweepDur)
	}
	stats := comp.WantedCache().SnapshotStats()
	if stats.FullReads != 1 || stats.IncrementalReads != 1 || stats.DeltaChecks != 1 {
		t.Fatalf("scale stats = %+v, want FullReads=1 IncrementalReads=1 DeltaChecks=1", stats)
	}
	assertWantedEquivalent(t, "scale incremental vs full", w2, deriveFullWantedForTest(t, ctx, st))
}
