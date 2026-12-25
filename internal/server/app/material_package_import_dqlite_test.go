//go:build linux && dqlite

package app

import (
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1105 on three native members, all online. A catalog package imported
// on one member, installed there and named by a replicated row, reaches
// every other member through its own completion: each derives the package
// from the row, asks the other members in turn on the holder routes and
// installs the archive whose tree digest the row names, with no publication
// and no step of the importer beyond its own completion (ADR 0148 decision
// 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAnImportedCatalogPackageReachesEveryMember ./internal/server/app
func TestNativeAnImportedCatalogPackageReachesEveryMember(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	digest := installTestPackage(t, b.bundles[0].dataDir, fetchPackageFiles(t, "Imported"))
	row := store.InferenceModel{ModelID: "org/imported", Source: "user", PackageDigest: digest}
	if err := b.stores[0].DB().WithContext(ctx).Create(&row).Error; err != nil {
		t.Fatal(err)
	}

	// Each member's App as its replication loop has it: its store, its
	// data directory and its holder routes, which see the cluster's
	// members.
	members := make([]store.ClusterTransportMember, 0, len(b.databases))
	for i, db := range b.databases {
		members = append(members, store.ClusterTransportMember{ID: db.ID, KeyFingerprint: b.keys[i]})
	}
	apps := make([]*App, len(b.bundles))
	for i := range b.bundles {
		apps[i] = &App{cfg: Config{DataDir: b.bundles[i].dataDir}, store: b.stores[i]}
		apps[i].materials.Holders.Store(b.receivers[i].Holders())
		b.receivers[i].Holders().ObserveMembers(members)
	}
	installed := func(i int) bool {
		catalog, err := os.OpenRoot(filepath.Join(b.bundles[i].dataDir, "catalog-packages"))
		if err != nil {
			return false
		}
		defer catalog.Close()
		_, err = packages.LoadRootContext(ctx, catalog, digest)
		return err == nil
	}

	// One full pass of each member, the importer first, as their loops
	// run them, at most twice.
	for round := 1; round <= 2; round++ {
		for i := range apps {
			apps[i].completeMaterialsLogged(ctx, b.bundles[i], b.member(i))
		}
		if installed(1) && installed(2) {
			break
		}
	}
	for i := range apps {
		if !installed(i) {
			t.Fatalf("member %d has no installed copy of the imported package after two full passes of every member", i)
		}
		if !b.receivers[i].Holders().Opened() {
			t.Fatalf("member %d's holder routes are closed after its completions", i)
		}
	}
}
