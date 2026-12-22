//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// offlineImportPasses is how many full syncs of every member after an
// offline import may run before every member holds what it imported.
const offlineImportPasses = 2

// allOnlineDataTier is three native members, all online, that have run one
// full sync each, as a cluster does before anyone imports: each derived its
// wanted set and opened its holder routes. published is each member's
// pointer then.
type allOnlineDataTier struct {
	f         *candidateGrantFixture
	members   materialSyncMembers
	published []string
}

func newAllOnlineDataTier(t *testing.T, ctx context.Context) *allOnlineDataTier {
	t.Helper()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	publishSetupManifests(t, len(f.bundles), func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	})
	c := &allOnlineDataTier{f: f}
	if f.syncUntil(t, ctx, &c.members, 1, func() bool { return true }) != 1 {
		t.Fatal("the steady full sync did not run")
	}
	c.ready(t, ctx, "before the import")
	for i := range f.bundles {
		c.published = append(c.published, c.pointer(t, ctx, i))
	}
	return c
}

func (c *allOnlineDataTier) pointer(t *testing.T, ctx context.Context, i int) string {
	t.Helper()
	record, err := c.f.stores[i].MaterialManifestBySource(ctx, int64(c.f.databases[i].ID))
	if err != nil {
		t.Fatal(err)
	}
	return record.Digest
}

// ready fails the test when any member's readiness proof would close it.
func (c *allOnlineDataTier) ready(t *testing.T, ctx context.Context, stage string) {
	t.Helper()
	for i := range c.f.bundles {
		ok, err := checkJoinedStoreMaterialReadiness(ctx, c.f.stores[i], c.f.bundles[i], c.f.databases[i].ID, Config{DataDir: c.f.bundles[i].dataDir})
		if err != nil || !ok {
			t.Fatalf("%s: member %d would close business admission: ready=%v err=%v", stage, i, ok, err)
		}
	}
}

// reachEveryMember runs full syncs of every member, round after round, for
// at most offlineImportPasses rounds, and fails the test for each member
// held does not answer nil for by then. It answers the round in which each
// member first held it.
func (c *allOnlineDataTier) reachEveryMember(t *testing.T, ctx context.Context, what string, held func(i int) error) [3]int {
	t.Helper()
	var at [3]int
	round := 0
	c.f.syncUntil(t, ctx, &c.members, offlineImportPasses, func() bool {
		round++
		c.ready(t, ctx, fmt.Sprintf("after full sync round %d", round))
		all := true
		for i := range c.f.bundles {
			if at[i] == 0 && held(i) == nil {
				at[i] = round
			}
			all = all && at[i] != 0
		}
		return all
	})
	for i := range c.f.bundles {
		if at[i] == 0 {
			t.Errorf("member %d has no %s after %d full syncs: %v", i, what, offlineImportPasses, held(i))
		}
	}
	t.Logf("first full sync round holding the %s per member: %v", what, at)
	return at
}

// unchanged fails the test when a member published a new manifest or its
// own check or proof would close it: data-tier files are no trust root.
func (c *allOnlineDataTier) unchanged(t *testing.T, ctx context.Context) {
	t.Helper()
	f := c.f
	for i := range f.bundles {
		if got := c.pointer(t, ctx, i); got != c.published[i] {
			t.Errorf("member %d published a new manifest for data-tier files: %s, was %s", i, got, c.published[i])
		}
		sourceID, sourceKey, expected, peers, err := materialSenderMembers(ctx, f.stores[i], f.bundles[i])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkMaterialReplicationRestart(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], sourceID, sourceKey, expected, peers, nil); err != nil {
			t.Errorf("member %d self-check after the import closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
	}
	c.ready(t, ctx, "at the end")
}

// GWKS-1105 on three native members, all online: one member imports a
// catalog package. Before ADR 0148 every member's readiness proof stopped
// at consumer_references, the receivers refused the importer's manifest as
// MATERIAL_MANIFEST_REFERENCES_NOT_PORTABLE, and over 120 s no moment had
// all three ready while neither peer received the package. Now it is data
// tier (ADR 0148 decisions 1 to 4): no manifest lists it, no member closes,
// and within offlineImportPasses full syncs of every member each one holds
// the package, checked by its tree digest. The members run in the order
// that is worst for the peers: both peers before the importer in every
// round.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAnOfflineImportReachesEveryMemberOfAnAllOnlineCluster ./internal/server/app/
func TestNativeAnOfflineImportReachesEveryMemberOfAnAllOnlineCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	c := newAllOnlineDataTier(t, ctx)
	f := c.f

	packageDigest := importCatalogPackage(t, f, 2)
	c.ready(t, ctx, "right after the import")

	c.reachEveryMember(t, ctx, "catalog package "+packageDigest, func(i int) error { return holdsCatalogPackage(ctx, f, i, packageDigest) })
	c.unchanged(t, ctx)
}

// A data-class file that only the member that wrote it holds, at its
// consumer path with no canonical copy and no index row, reaches every
// member of an all-online cluster once a committed row names it: the
// writer's completion copies and indexes it, and the others fetch it from
// the writer, within offlineImportPasses full syncs of every member, with
// both others before the writer in every round. No member closes and none
// publishes a new manifest (ADR 0148 decisions 1 to 4). It uses an offline
// image row and blob; no writer in this repository writes one today, so
// this proves the completion's mechanism, not an import path.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAFileOnlyItsWriterHoldsReachesEveryMemberOnceARowNamesIt ./internal/server/app/
func TestNativeAFileOnlyItsWriterHoldsReachesEveryMemberOnceARowNamesIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	c := newAllOnlineDataTier(t, ctx)
	f := c.f

	const writer = 2
	blob, blobName, _ := writeOfflineImage(t, ctx, f, writer, func(digest string) string { return "offline-runner-" + digest[:12] + ".tar" })
	blobPath := func(i int) string { return filepath.Join(f.bundles[i].dataDir, "images", blobName) }
	c.ready(t, ctx, "right after the row")

	c.reachEveryMember(t, ctx, "offline image blob "+blobName, func(i int) error {
		got, err := os.ReadFile(blobPath(i))
		if err != nil {
			return err
		}
		if !bytes.Equal(got, blob) {
			return os.ErrInvalid
		}
		return nil
	})
	c.unchanged(t, ctx)
}

// importCatalogPackage imports a catalog package on member importer as POST
// /api/v1/inference-templates/import does with a .gpuworks-catalog.tar.gz:
// the archive is checked and stored under catalog-packages/<tree digest>,
// then the models are written with that digest. It answers the digest.
func importCatalogPackage(t *testing.T, f *candidateGrantFixture, importer int) string {
	t.Helper()
	var archive bytes.Buffer
	if err := inferencecatalog.PackPackage(&archive, fsFixture(fetchPackageFiles(t, "offline import"))); err != nil {
		t.Fatal(err)
	}
	read, err := inferencecatalog.ReadPackageArchive(bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	catalogPackages, err := packages.New(filepath.Join(f.bundles[importer].dataDir, "catalog-packages"))
	if err != nil {
		t.Fatal(err)
	}
	packageDigest, _, err := catalogPackages.Put(read.FS)
	if err != nil {
		t.Fatalf("store the imported package: %v", err)
	}
	models, err := inferencecatalog.ToFlatStoreModels(read.Package.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	for i := range models {
		models[i].PackageDigest = packageDigest
		for j := range models[i].Specs {
			models[i].Specs[j].PackageDigest = packageDigest
		}
	}
	if err := f.stores[importer].ImportUserInferenceCatalog(models, false); err != nil {
		t.Fatalf("import the package's models: %v", err)
	}
	return packageDigest
}

// holdsCatalogPackage answers nil when member i holds the catalog package
// with tree digest digest.
func holdsCatalogPackage(ctx context.Context, f *candidateGrantFixture, i int, digest string) error {
	root, err := os.OpenRoot(filepath.Join(f.bundles[i].dataDir, "catalog-packages"))
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = packages.LoadRootContext(ctx, root, digest)
	return err
}

// writeOfflineImage writes an offline image blob under member writer's
// images/, with the name named gives its digest, then commits the row
// naming it by digest and length. It answers the blob, its file name and
// the row.
func writeOfflineImage(t *testing.T, ctx context.Context, f *candidateGrantFixture, writer int, named func(digest string) string) ([]byte, string, store.Image) {
	t.Helper()
	blob := []byte("docker save of registry.example/offline/runner:v1 " + time.Now().UTC().Format(time.RFC3339Nano))
	blobDigest := materialTestDigest(blob)
	blobName := named(blobDigest)
	blobPath := filepath.Join(f.bundles[writer].dataDir, "images", blobName)
	if err := os.MkdirAll(filepath.Dir(blobPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, blob, 0o640); err != nil {
		t.Fatal(err)
	}
	image := store.Image{Name: "offline runner", ImageRef: "registry.example/offline/runner:v1", Source: "custom", Enabled: true,
		OfflineBlobPath: blobName, OfflineBlobSHA256: blobDigest, OfflineBlobBytes: int64(len(blob))}
	if err := f.stores[writer].DB().WithContext(ctx).Create(&image).Error; err != nil {
		t.Fatalf("commit the offline image row: %v", err)
	}
	return blob, blobName, image
}

// oneMemberDown is the all-online cluster after one member stopped
// answering its peers: its holder routes hang up and it runs no full syncs.
// Its database member keeps voting in this fixture, so the scene is the
// material paths with a member down, not a lost majority.
type oneMemberDown struct {
	*allOnlineDataTier
	down int
}

func newOneMemberDown(t *testing.T, ctx context.Context, down int) *oneMemberDown {
	t.Helper()
	c := &oneMemberDown{allOnlineDataTier: newAllOnlineDataTier(t, ctx), down: down}
	c.f.down[down].Store(true)
	return c
}

// online runs full syncs of the members that are up, round after round,
// for at most rounds rounds or until done answers true, and fails the test
// when one of them would close; it checks their readiness after each
// round. It answers the round done first held in, 0 when it never did.
func (c *oneMemberDown) online(t *testing.T, ctx context.Context, rounds int, done func() bool) int {
	t.Helper()
	f := c.f
	for round := 1; round <= rounds; round++ {
		for i := range f.bundles {
			if i == c.down {
				continue
			}
			if err := f.fullSync(t, ctx, &c.members, i); err != nil {
				if materialReplicationFailureInvalidates(err) {
					t.Fatalf("round %d with member %d down: member %d's full sync would close it: %v", round, c.down, i, err)
				}
				t.Logf("round %d with member %d down: member %d's full sync did not finish, which closes nothing: %v", round, c.down, i, err)
			}
			ok, err := checkJoinedStoreMaterialReadiness(ctx, f.stores[i], f.bundles[i], f.databases[i].ID, Config{DataDir: f.bundles[i].dataDir})
			if err != nil || !ok {
				t.Fatalf("round %d with member %d down: member %d would close business admission: ready=%v err=%v", round, c.down, i, ok, err)
			}
		}
		if done() {
			return round
		}
	}
	return 0
}

// reachOnline fails the test unless every member that is up holds what
// held checks within offlineImportPasses rounds.
func (c *oneMemberDown) reachOnline(t *testing.T, ctx context.Context, what string, held func(i int) error) {
	t.Helper()
	all := func() bool {
		for i := range c.f.bundles {
			if i != c.down && held(i) != nil {
				return false
			}
		}
		return true
	}
	if c.online(t, ctx, offlineImportPasses, all) == 0 {
		for i := range c.f.bundles {
			if i != c.down {
				t.Errorf("member %d has no %s after %d full syncs with member %d down: %v", i, what, offlineImportPasses, c.down, held(i))
			}
		}
	}
}

// unchangedOnline fails the test when a member that is up published a new
// manifest, or its self-check would close it; with a member down the check
// may end without a verdict.
func (c *oneMemberDown) unchangedOnline(t *testing.T, ctx context.Context) {
	t.Helper()
	f := c.f
	for i := range f.bundles {
		if i == c.down {
			continue
		}
		if got := c.pointer(t, ctx, i); got != c.published[i] {
			t.Errorf("member %d published a new manifest for data-tier files: %s, was %s", i, got, c.published[i])
		}
		sourceID, sourceKey, expected, peers, err := materialSenderMembers(ctx, f.stores[i], f.bundles[i])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkMaterialReplicationRestart(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], sourceID, sourceKey, expected, peers, nil); err != nil && materialReplicationFailureInvalidates(err) {
			t.Errorf("member %d self-check with member %d down would close it: %v", i, c.down, err)
		}
	}
}

// comeBack lets the down member answer again and fails the test unless,
// within offlineImportPasses rounds of every member's full syncs, held
// answers nil for it.
func (c *oneMemberDown) comeBack(t *testing.T, ctx context.Context, what string, held func(i int) error) {
	t.Helper()
	c.f.down[c.down].Store(false)
	c.reachEveryMember(t, ctx, what, held)
}

// GWKS-1105, one member down: another member imports a catalog package.
// No member closes and none publishes a new manifest; the members that are
// up hold the package within offlineImportPasses full syncs, and the member
// that was down holds it within as many once it is back (ADR 0148
// decisions 1 to 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeACatalogImportReachesTheMembersThatAreUpWhileOneIsDown ./internal/server/app/
func TestNativeACatalogImportReachesTheMembersThatAreUpWhileOneIsDown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	c := newOneMemberDown(t, ctx, 1)
	packageDigest := importCatalogPackage(t, c.f, 2)
	held := func(i int) error { return holdsCatalogPackage(ctx, c.f, i, packageDigest) }
	c.reachOnline(t, ctx, "catalog package "+packageDigest, held)
	c.unchangedOnline(t, ctx)
	c.comeBack(t, ctx, "catalog package "+packageDigest, held)
	c.unchanged(t, ctx)
}

// GWKS-1105, one member down: a member adds an offline image (its blob and
// then the row naming it), and later the row is deleted. No member closes
// and none publishes a new manifest. The members that are up hold the blob
// within offlineImportPasses full syncs; after the row goes, nothing
// reports it missing, and once the files are past their grace the members
// that are up remove the blob and then their canonical copy (ADR 0148
// decisions 1 to 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAnOfflineImageAddedAndRemovedWhileAMemberIsDownClosesNoMember ./internal/server/app/
func TestNativeAnOfflineImageAddedAndRemovedWhileAMemberIsDownClosesNoMember(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	c := newOneMemberDown(t, ctx, 0)
	f := c.f
	const writer = 2
	// Named by its content, as only such a blob is ever removed.
	blob, blobName, image := writeOfflineImage(t, ctx, f, writer, func(digest string) string { return digest + ".tar" })
	blobPath := func(i int) string { return filepath.Join(f.bundles[i].dataDir, "images", blobName) }
	copyPath := func(i int) string {
		digest := image.OfflineBlobSHA256
		return filepath.Join(f.bundles[i].dataDir, "material-replicas", digest[:2], digest)
	}
	c.reachOnline(t, ctx, "offline image blob "+blobName, func(i int) error {
		got, err := os.ReadFile(blobPath(i))
		if err == nil && !bytes.Equal(got, blob) {
			err = os.ErrInvalid
		}
		return err
	})
	c.unchangedOnline(t, ctx)

	if err := f.stores[writer].DB().WithContext(ctx).Unscoped().Delete(&image).Error; err != nil {
		t.Fatalf("delete the offline image row: %v", err)
	}
	// Past the grace of one full sync interval on every member that is up.
	old := time.Now().Add(-time.Hour)
	for i := range f.bundles {
		if i == c.down {
			continue
		}
		for _, path := range []string{blobPath(i), copyPath(i)} {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	gone := func() bool {
		for i := range f.bundles {
			if i == c.down {
				continue
			}
			for _, path := range []string{blobPath(i), copyPath(i)} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					return false
				}
			}
		}
		return true
	}
	// Two derivations without the row remove the blob; its canonical copy
	// stays one cleanup longer.
	if c.online(t, ctx, 3, gone) == 0 {
		t.Errorf("the members that are up still hold the blob or its copy three full syncs after its row went")
	}
	for i := range f.bundles {
		if i == c.down {
			continue
		}
		if last, ok := c.members.apps[i].materials.Completion.Last(); !ok || len(last.Items) != 0 {
			t.Errorf("member %d still wants material after the row went: %+v (%v)", i, last.Items, ok)
		}
	}
	c.unchangedOnline(t, ctx)
}

// GWKS-1105, one member down: a member keeps an uploaded tokenizer and a
// server-load benchmark run names it. No member closes and none publishes
// a new manifest; the members that are up hold the tokenizer within
// offlineImportPasses full syncs, and the member that was down holds it
// within as many once it is back (ADR 0148 decisions 1 to 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAnUploadedTokenizerReachesTheMembersThatAreUpWhileOneIsDown ./internal/server/app/
func TestNativeAnUploadedTokenizerReachesTheMembersThatAreUpWhileOneIsDown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	c := newOneMemberDown(t, ctx, 2)
	f := c.f
	const uploader = 0
	body := []byte(`{"model":{"vocab":{"uploaded while a member is down":0}}}`)
	files := benchexec.TokenizerFiles{
		Dir:  filepath.Join(f.bundles[uploader].dataDir, "benchmark-artifacts"),
		Keep: benchmarkTokenizerKeeper(memberdata.NewMaterials(clusterMaterialHolder{S: f.memberApp(&c.members, uploader).matSvc(), Bundle: f.bundles[uploader].materialBundle()})),
	}
	name, err := files.Store(ctx, body, ".json")
	if err != nil {
		t.Fatalf("upload on member %d: %v", uploader, err)
	}
	if _, err := f.stores[uploader].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "uploaded while a member is down", LoadOrigin: "server", TokenizerRef: "artifact://" + name, State: "completed"}, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	held := func(i int) error {
		got, err := os.ReadFile(filepath.Join(f.bundles[i].dataDir, "benchmark-artifacts", name))
		if err == nil && !bytes.Equal(got, body) {
			err = os.ErrInvalid
		}
		return err
	}
	c.reachOnline(t, ctx, "uploaded tokenizer "+name, held)
	c.unchangedOnline(t, ctx)
	c.comeBack(t, ctx, "uploaded tokenizer "+name, held)
	c.unchanged(t, ctx)
}
