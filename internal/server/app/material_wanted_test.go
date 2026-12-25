//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The wanted set is read from the rows alone, in one snapshot, and has one
// fixed form (ADR 0148 decision 4): each data class's rows give an item with
// the class, the key the bytes are fetched by, the path consumers read and
// the length when a row records it. A tokenizer's digest prefix is resolved
// through the holder hints; a prefix nobody holds, or two files share, is a
// gap. Rows wrong by themselves are faults, never items.
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialWantedSetFromTheRows ./internal/server/app
func TestMaterialWantedSetFromTheRows(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB().WithContext(ctx)
	digest := func(c string) string { return strings.Repeat(c, 64) }

	image := store.Image{ImageRef: "wanted:image", OfflineBlobPath: "image.tar", OfflineBlobSHA256: digest("1"), OfflineBlobBytes: 7}
	badImage := store.Image{ImageRef: "wanted:bad", OfflineBlobPath: "../out.tar", OfflineBlobSHA256: digest("1"), OfflineBlobBytes: 7}
	catalog := store.InferenceModel{ModelID: "org/wanted", Source: "user", PackageDigest: digest("2")}
	logo := store.Model{Source: "modelscope", SourceID: "wanted/logo", Revision: "main", Name: "logo", LogoPath: digest("3") + ".png"}
	oldLogo := store.Model{Source: "modelscope", SourceID: "wanted/old", Revision: "main", Name: "old", LogoPath: "old.png"}
	held := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "held", LoadOrigin: "server", TokenizerRef: "artifact://tokenizer-" + digest("4")[:16] + ".json", State: "completed"}
	unheld := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "unheld", LoadOrigin: "server", TokenizerRef: "artifact://tokenizer-" + digest("5")[:16] + ".json", State: "completed"}
	ambiguous := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "ambiguous", LoadOrigin: "server", TokenizerRef: "artifact://tokenizer-" + digest("6")[:16] + ".tiktoken", State: "completed"}
	nodeRead := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "node", LoadOrigin: "node", TokenizerRef: "/models/tokenizer.json", State: "completed"}
	for _, row := range []any{&image, &badImage, &catalog, &logo, &oldLogo, &held, &unheld, &ambiguous, &nodeRead} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	detailName := fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", held.ID, digest("7"))
	published := store.BenchmarkPoint{RunID: held.ID, Seq: 1, DetailPath: "/elsewhere/benchmark-artifacts/" + detailName}
	fixedName := store.BenchmarkPoint{RunID: held.ID, Seq: 2, DetailPath: "run-1-point-2.jsonl.gz"}
	for _, point := range []*store.BenchmarkPoint{&published, &fixedName} {
		if err := db.Create(point).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Two releases of the same file want it once; a row without a digest
	// wants nothing.
	installMarketRelease(t, st, "P1", "sha256:"+digest("9"))
	installMarketRelease(t, st, "P2", "sha256:"+digest("9"))
	badRelease := installMarketRelease(t, st, "P3", "sha256:short").ID
	batch := store.BatchFile{ID: "file-wanted", TenantID: store.DefaultTenantID, Purpose: "batch", Filename: "in.jsonl", Bytes: 9, SHA256: digest("8")}
	if err := db.Create(&batch).Error; err != nil {
		t.Fatal(err)
	}
	// Holder hints: one file for the held tokenizer's prefix, two files for
	// the ambiguous one's.
	heldDigest := digest("4")[:16] + strings.Repeat("0", 48)
	for i, d := range []string{heldDigest, digest("6")[:16] + strings.Repeat("1", 48), digest("6")[:16] + strings.Repeat("2", 48)} {
		hint := store.MaterialReplica{Digest: d, MemberID: int64(i + 1), Path: filepath.Join(root, "material-replicas", d[:2], d)}
		if err := db.Create(&hint).Error; err != nil {
			t.Fatal(err)
		}
	}

	var wanted materialWanted
	if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		wanted, err = materialWantedAt(ctx, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := []materialsync.Item{
		{Class: MaterialBatchFile, Key: digest("8"), Path: "batch-files/file-wanted", Bytes: 9},
		{Class: MaterialBenchmarkDetail, Key: digest("7"), Path: "benchmark-artifacts/" + detailName},
		{Class: MaterialBenchmarkInput, Key: heldDigest, Path: "benchmark-artifacts/tokenizer-" + digest("4")[:16] + ".json"},
		{Class: MaterialCatalogOriginal, Key: digest("9"), Path: "catalog-packages/received/" + digest("9")},
		{Class: MaterialCatalogPackage, Key: digest("2"), Path: "catalog-packages/" + digest("2")},
		{Class: MaterialModelLogo, Key: digest("3"), Path: "model-logos/" + digest("3") + ".png"},
		{Class: MaterialOfflineImage, Key: digest("1"), Path: "images/image.tar", Bytes: 7},
	}
	if !slices.Equal(wanted.Items, want) {
		t.Fatalf("wanted items\n got %+v\nwant %+v", wanted.Items, want)
	}
	gaps := map[string]string{}
	for _, gap := range wanted.Gaps {
		if gap.Class != MaterialBenchmarkInput {
			t.Fatalf("gap of class %s: %+v", gap.Class, gap)
		}
		gaps[gap.Path] = gap.Reason
	}
	if len(gaps) != 2 || gaps["benchmark-artifacts/tokenizer-"+digest("5")[:16]+".json"] != "no member holds the tokenizer" ||
		gaps["benchmark-artifacts/tokenizer-"+digest("6")[:16]+".tiktoken"] != "more than one file has the tokenizer's digest prefix" {
		t.Fatalf("gaps %+v, want the unheld and the ambiguous tokenizer", wanted.Gaps)
	}
	faults := map[string]bool{}
	for _, fault := range wanted.Faults {
		faults[fault.String()] = true
	}
	for _, fault := range []string{
		fmt.Sprintf("%s image %d: offline_blob_path is not a plain file name", MaterialOfflineImage, badImage.ID),
		fmt.Sprintf("%s model %d: the logo is not named by its content", MaterialModelLogo, oldLogo.ID),
		fmt.Sprintf("%s benchmark point %d of run %d: the detail file has a fixed name without its digest", MaterialBenchmarkDetail, fixedName.ID, held.ID),
		fmt.Sprintf("%s community release %d: the row has no valid received file digest", MaterialCatalogOriginal, badRelease),
	} {
		if !faults[fault] {
			t.Errorf("fault %q missing from %v", fault, wanted.Faults)
		}
	}
	if len(wanted.Faults) != 4 {
		t.Fatalf("faults %v, want exactly four", wanted.Faults)
	}
}

// A read that fails is no wanted set, never an empty one (ADR 0148
// decision 4: a failed derivation deletes nothing), whichever read it is.
func TestMaterialWantedAtFailsWithAnyOfItsReads(t *testing.T) {
	for _, read := range []string{"images", "packages", "details", "logos", "tokenizers", "holders", "batch", "originals"} {
		broken := errors.New("no leader")
		wanted, err := materialWantedAt(t.Context(), failingWantedSource{failing: read, err: broken})
		if !errors.Is(err, broken) || wanted.Items != nil {
			t.Fatalf("derivation whose %s read failed: %+v, %v; want no wanted set and the read's error", read, wanted, err)
		}
	}
}

// A benchmark tokenizer class with no one registered place makes each
// managed tokenizer a gap, not a failed derivation: the rest of the wanted
// set still completes and the holder routes still open. Its holders are not
// asked (ADR 0148 decision 4).
func TestATokenizerClassWithoutOnePlaceIsAGap(t *testing.T) {
	src := failingWantedSource{failing: "holders", err: errors.New("the holders were asked")}
	runs, err := src.BenchmarkTokenizerRows(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	name := "tokenizer-" + strings.Repeat("c", 16) + ".json"
	two := []memberdata.Path{{Name: "benchmark-artifacts/tokenizer-*"}, {Name: "benchmark-inputs/tokenizer-*"}}
	for _, paths := range [][]memberdata.Path{nil, two} {
		var wanted materialWanted
		if err := wantTokenizers(t.Context(), src, runs, paths, &wanted); err != nil {
			t.Fatalf("%d registered places: the derivation failed: %v", len(paths), err)
		}
		want := []materialWantedGap{{Class: MaterialBenchmarkInput, Path: name, Reason: "benchmark tokenizers have no one place in the data directory"}}
		if len(wanted.Items) != 0 || !slices.Equal(wanted.Gaps, want) {
			t.Fatalf("%d registered places: items %+v gaps %+v, want only the gap %+v", len(paths), wanted.Items, wanted.Gaps, want)
		}
	}
	// With its one place the holders are asked, and their failure fails the
	// derivation as before.
	var wanted materialWanted
	if err := wantTokenizers(t.Context(), src, runs, two[:1], &wanted); err == nil {
		t.Fatal("with one place the holders were not asked")
	}
}

// failingWantedSource answers the read named failing with err and every
// other read with rows: one tokenizer run, so the holder read happens.
type failingWantedSource struct {
	failing string
	err     error
}

func (f failingWantedSource) fail(read string) error {
	if read == f.failing {
		return f.err
	}
	return nil
}
func (f failingWantedSource) OfflineImageBlobRows(context.Context) ([]materialmodel.ImageRow, error) {
	return nil, f.fail("images")
}
func (f failingWantedSource) CompleteCatalogPackageReferences(context.Context) (materialmodel.CatalogPackageReferences, error) {
	return materialmodel.CatalogPackageReferences{}, f.fail("packages")
}
func (f failingWantedSource) BenchmarkDetailRows(context.Context) ([]materialmodel.BenchmarkPointRow, error) {
	return nil, f.fail("details")
}
func (f failingWantedSource) ModelLogoRows(context.Context) ([]materialmodel.ModelRow, error) {
	return nil, f.fail("logos")
}
func (f failingWantedSource) BenchmarkTokenizerRows(context.Context) ([]materialmodel.BenchmarkRunRow, error) {
	if err := f.fail("tokenizers"); err != nil {
		return nil, err
	}
	return []materialmodel.BenchmarkRunRow{{ID: 1, LoadOrigin: "server", TokenizerRef: "artifact://tokenizer-" + strings.Repeat("c", 16) + ".json"}}, nil
}
func (f failingWantedSource) BatchFileDigestsAcrossTenants(context.Context) ([]materialmodel.BatchFileDigest, error) {
	return nil, f.fail("batch")
}
func (f failingWantedSource) BatchResultSegmentRows(context.Context) ([]materialmodel.BatchResultSegmentRow, error) {
	return nil, f.fail("batch-segments")
}
func (f failingWantedSource) CatalogOriginalRows(context.Context) ([]materialmodel.CatalogOriginalRow, error) {
	return nil, f.fail("originals")
}
func (f failingWantedSource) MaterialHoldersWithPrefix(context.Context, string) ([]materialmodel.MaterialHolder, error) {
	return nil, f.fail("holders")
}
