//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-792 on three native members: replicated rows whose material reference
// is wrong in a way the row alone shows (an offline image naming a file
// outside its directory or carrying no valid digest, a catalog package
// reference that is not a SHA-256, a benchmark detail or model logo path
// that is not a plain file name). Every member reads the same rows, so
// before the fix each one failed every member's full pass, self-check and
// readiness proof, closing business on all three. Now each is left out and
// reported, by count and row, and no member closes (ADR 0095 decision 12).
// A valid row whose bytes no member has stays in the wanted set, so the
// completion still fetches it, and like every data-tier finding it closes
// no member (ADR 0148).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,linux -run TestNativeRowsWrongByThemselvesCloseNoMember ./internal/server/app/
func TestNativeRowsWrongByThemselvesCloseNoMember(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int, installed string) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], installed, installed == "", enrollmentNativeLog())
	}
	pointer := func(i int) store.MaterialManifestRecord {
		t.Helper()
		record, err := f.stores[i].MaterialManifestBySource(ctx, int64(f.databases[i].ID))
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	selfCheck := func(i int) error {
		t.Helper()
		sourceID, sourceKey, expected, members, err := materialSenderMembers(ctx, f.stores[i], f.bundles[i])
		if err != nil {
			t.Fatal(err)
		}
		_, err = checkMaterialReplicationRestart(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], sourceID, sourceKey, expected, members, nil)
		return err
	}
	ready := func(i int) {
		t.Helper()
		ok, err := checkJoinedStoreMaterialReadiness(ctx, f.stores[i], f.bundles[i], f.databases[i].ID, Config{DataDir: f.bundles[i].dataDir})
		if err != nil || !ok {
			t.Fatalf("member %d lost its readiness proof: ready=%v err=%v", i, ok, err)
		}
	}
	publishSetupManifests(t, len(f.bundles), func(i int) error { return pass(i, "") })
	published := []string{pointer(0).Digest, pointer(1).Digest, pointer(2).Digest}

	db := f.stores[0].DB().WithContext(ctx)
	digest := strings.Repeat("a", 64)
	escaping := store.Image{ImageRef: "row-fault:escape", OfflineBlobPath: "../outside.tar", OfflineBlobSHA256: digest, OfflineBlobBytes: 7}
	undigested := store.Image{ImageRef: "row-fault:digest", OfflineBlobPath: "undigested.tar", OfflineBlobSHA256: "short", OfflineBlobBytes: 7}
	catalogModel := store.InferenceModel{ModelID: "org/row-fault", Source: "user", PackageDigest: "short"}
	run := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "row fault", LoadOrigin: "server", KeepDetail: true, State: "completed"}
	logo := store.Model{Source: "modelscope", SourceID: "row/fault", Revision: "main", Name: "row fault", LogoPath: "../escape.png"}
	for _, row := range []any{&escaping, &undigested, &catalogModel, &run, &logo} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	point := store.BenchmarkPoint{RunID: run.ID, Seq: 1, DetailPath: "sub/run-1-point-1.jsonl.gz"}
	if err := db.Create(&point).Error; err != nil {
		t.Fatal(err)
	}
	want := []MaterialRowFault{
		{Class: MaterialCatalogPackage, Row: fmt.Sprintf("inference model %d", catalogModel.ID), Reason: "the package reference is not valid JSON or not a SHA-256"},
		{Class: MaterialOfflineImage, Row: fmt.Sprintf("image %d", escaping.ID), Reason: "offline_blob_path is not a plain file name"},
		{Class: MaterialOfflineImage, Row: fmt.Sprintf("image %d", undigested.ID), Reason: "the row has no valid offline blob digest and size"},
		{Class: MaterialBenchmarkDetail, Row: fmt.Sprintf("benchmark point %d of run %d", point.ID, run.ID), Reason: "the reference is not this point's detail file"},
		{Class: MaterialModelLogo, Row: fmt.Sprintf("model %d", logo.ID), Reason: "the reference is not a plain file name"},
	}
	for i := range f.bundles {
		inventory, err := InspectRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i])
		if err != nil {
			t.Fatalf("member %d inventory with rows wrong by themselves closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if !slices.Equal(inventory.RowFaults, want) {
			t.Fatalf("member %d row faults = %+v, want %+v", i, inventory.RowFaults, want)
		}
		if err := selfCheck(i); err != nil {
			t.Fatalf("member %d self-check with rows wrong by themselves closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if err := pass(i, published[i]); err != nil {
			t.Fatalf("member %d pass with rows wrong by themselves closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if got := pointer(i).Digest; got != published[i] {
			t.Fatalf("member %d republished for rows that name no material", i)
		}
	}
	for i := range f.bundles {
		ready(i)
	}

	// Leaving such rows out must not hide a real one. A valid offline image
	// row whose bytes no member has stays in the wanted set, so the
	// completion fetches it; it is data tier, so it closes no member and
	// changes no manifest (ADR 0148: data classes only degrade).
	if err := db.Create(&store.Image{ImageRef: "row-fault:valid", OfflineBlobPath: "valid.tar", OfflineBlobSHA256: digest, OfflineBlobBytes: 7}).Error; err != nil {
		t.Fatal(err)
	}
	var wanted materialWanted
	if err := f.stores[0].WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		wanted, err = materialWantedAt(ctx, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(wanted.Items, func(item materialsync.Item) bool { return item.Key == digest }) {
		t.Fatalf("the valid offline image row is left out of the wanted set: %+v", wanted.Items)
	}
	if err := pass(0, ""); err != nil {
		t.Fatalf("source pass with a valid offline image row and no bytes closes=%v: %v", materialReplicationFailureInvalidates(err), err)
	}
	if got := pointer(0).Digest; got != published[0] {
		t.Fatal("the source republished for a data-tier file it lacks")
	}
	for i := range f.bundles {
		ready(i)
	}
}
