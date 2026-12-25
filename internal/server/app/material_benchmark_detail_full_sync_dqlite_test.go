//go:build linux && dqlite

package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-865 on three native members: a server-origin benchmark that keeps
// detail runs on one member. That member publishes each point's detail file
// and then commits its reference, which every member sees at once. The
// detail is data (ADR 0148 decisions 1 and 2): no member publishes a
// manifest for it, no member closes while the others lack it, and every
// member's full sync brings it. Other bytes at its path, or losing it, are
// no verdict on a member either; the next full sync fetches a lost one.
//
// The fixture's members have different data directories, so the row names the
// file by its plain name; on a real cluster the members share one data path
// and the writer's absolute path names the same file.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 -run TestNativeABenchmarkDetailReachesEveryMemberWithoutAPublication ./internal/server/app/
func TestNativeABenchmarkDetailReachesEveryMemberWithoutAPublication(t *testing.T) {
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
	ready := func(i int, when string) {
		t.Helper()
		ok, err := checkJoinedStoreMaterialReadiness(ctx, f.stores[i], f.bundles[i], f.databases[i].ID, Config{DataDir: f.bundles[i].dataDir})
		if err != nil || !ok {
			t.Fatalf("member %d lost its readiness proof %s: ready=%v err=%v", i, when, ok, err)
		}
	}
	for i, bundle := range f.bundles {
		if err := os.MkdirAll(filepath.Join(bundle.dataDir, "benchmark-artifacts"), 0700); err != nil {
			t.Fatalf("member %d artifact directory: %v", i, err)
		}
	}
	run := &store.BenchmarkRun{Name: "server-origin keep-detail", LoadOrigin: "server", KeepDetail: true, State: "running"}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(run, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	for i := range f.bundles {
		if err := pass(i, ""); err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	published := []store.MaterialManifestRecord{pointer(0), pointer(1), pointer(2)}
	for i := range f.bundles {
		ready(i, "before the benchmark wrote a point")
	}

	// The writer finishes a point: bytes first, then the reference
	// (ADR 0118 decision 4).
	root := filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts")
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	fmt.Fprintf(gz, `{"version":1,"run_id":%d,"point_seq":1,"session_id":"s","turn":1}`+"\n", run.ID)
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	staged := benchexec.DetailStagingPath(root, run.ID, 1)
	if err := os.WriteFile(staged, compressed.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	detail, err := benchexec.PublishDetail(root, run.ID, 1, staged)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(detail)
	if err := f.stores[0].InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, DetailPath: name}); err != nil {
		t.Fatal(err)
	}

	// No manifest lists the detail and no check waits for one: every proof
	// and self-check holds, and no pass publishes it.
	for i := range f.bundles {
		ready(i, "before the others have the new detail")
		if err := selfCheck(i); err != nil {
			t.Fatalf("member %d self-check on a new detail closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if err := pass(i, published[i].Digest); err != nil {
			t.Fatalf("member %d pass on a new detail closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if got := pointer(i); got.Digest != published[i].Digest {
			t.Fatalf("member %d published a manifest for a benchmark detail", i)
		}
	}

	// Full syncs: the writer keeps a canonical copy and the others fetch it.
	var members materialSyncMembers
	consumer := func(i int) string { return filepath.Join(f.bundles[i].dataDir, "benchmark-artifacts", name) }
	everyMember := func() bool {
		for i := range f.bundles {
			if got, err := os.ReadFile(consumer(i)); err != nil || !bytes.Equal(got, compressed.Bytes()) {
				return false
			}
		}
		return true
	}
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		t.Fatal("not every member has the detail after three full syncs")
	}
	for i := range f.bundles {
		ready(i, "after every member has the new detail")
		if err := selfCheck(i); err != nil {
			t.Fatalf("member %d self-check after every member has the detail: %v", i, err)
		}
	}

	// Other bytes at a detail's path are no verdict on the member that holds
	// them (ADR 0148 decision 1): its proof and its own check hold.
	replace := func(i int, body []byte) {
		t.Helper()
		if err := os.Remove(consumer(i)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(consumer(i), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	replace(2, []byte("other detail bytes"))
	ready(2, "with other bytes at a detail")
	if err := selfCheck(2); err != nil {
		t.Fatalf("member 2 self-check with other bytes at a detail: %v", err)
	}
	replace(2, compressed.Bytes())

	// Nor is losing it: a member that lost the file and its copy closes
	// nothing, and its next full sync fetches the detail again.
	digest := materialTestDigest(compressed.Bytes())
	for _, lost := range []string{consumer(1), filepath.Join(f.bundles[1].dataDir, "material-replicas", digest[:2], digest)} {
		if err := os.Remove(lost); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	ready(1, "after losing a detail")
	if err := selfCheck(1); err != nil {
		t.Fatalf("follower self-check after losing a detail: %v", err)
	}
	if err := pass(1, ""); err != nil && materialReplicationFailureInvalidates(err) {
		t.Fatalf("follower pass after losing a detail would close it: %v", err)
	}
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		t.Fatal("the follower did not get its lost detail back within three full syncs")
	}
}
