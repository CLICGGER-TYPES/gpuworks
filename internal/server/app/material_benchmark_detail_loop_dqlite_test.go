//go:build linux && dqlite

package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-865 through the production replication loop on three native members.
// The member running a server-origin keep-detail benchmark (member 0, as the
// leader is) writes a point's detail and commits its reference. The detail
// is data (ADR 0148 decisions 1 and 2): the writer's loop publishes no
// manifest for it and keeps a canonical copy, and the other members' full
// syncs fetch it from there. Its admission never closes on the way: not on
// the reference, nor on another member's full sync. A member whose
// admission stays open keeps its business generation, and so the controller
// term that runs the benchmark. The other members' proofs hold too.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeABenchmarkDetailClosesNoMemberThroughTheReplicationLoop ./internal/server/app
func TestNativeABenchmarkDetailClosesNoMemberThroughTheReplicationLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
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
		// Setup only: on a loaded machine a peer may answer that the
		// manifest changed while it checked; the next pass completes it.
		var err error
		for range 3 {
			if err = replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog()); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	before, err := f.stores[0].MaterialManifestBySource(ctx, int64(f.databases[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	m := startVetoMember(t, ctx, f)
	m.run(ctx)
	m.settle(t, ctx)
	closesBefore := len(m.causesSince(0))
	followersReady := func(when string) {
		t.Helper()
		for _, i := range []int{1, 2} {
			ok, err := checkJoinedStoreMaterialReadiness(ctx, f.stores[i], f.bundles[i], f.databases[i].ID, Config{DataDir: f.bundles[i].dataDir})
			if err != nil || !ok {
				t.Fatalf("member %d proof %s: ready=%v err=%v", i, when, ok, err)
			}
		}
	}

	// The benchmark finishes a point: bytes first, then the reference (ADR
	// 0118 decision 4). The writer stores its absolute path, which on a real
	// cluster's shared data path names the same file on every member; the
	// fixture members have their own data directories, so the row holds the
	// plain name.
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
	if ready, err := m.gate.Reprove(ctx); err != nil || !ready {
		t.Fatalf("writer proof before the followers have the detail: ready=%v err=%v", ready, err)
	}
	followersReady("before they have the detail")

	// Full passes come every five intervals; the followers' full syncs
	// fetch the detail once the writer's has kept its copy.
	var members materialSyncMembers
	f.followersFetch(t, ctx, &members, filepath.Join("benchmark-artifacts", name), compressed.Bytes(), func() string {
		return fmt.Sprintf("closes %v, pass failures %v", m.causesSince(closesBefore), m.passFailures())
	})
	m.passesEnd(t, ctx, 1)
	if current, err := f.stores[0].MaterialManifestBySource(ctx, int64(f.databases[0].ID)); err != nil || current.Digest != before.Digest {
		t.Fatalf("the writer published a manifest for a benchmark detail (changed=%v): %v", current.Digest != before.Digest, err)
	}
	// The gate has no worker renewing it, so its proof may run out; that is
	// the only close allowed.
	if closes := m.causesSince(closesBefore); slices.ContainsFunc(closes, func(c admissionCloseCause) bool { return c != closeProofExpired }) {
		t.Fatalf("a benchmark detail closed the member that wrote it: %v (pass failures %v)", closes, m.passFailures())
	}
	if ready, err := m.gate.Reprove(ctx); err != nil || !ready {
		t.Fatalf("writer proof after the followers fetched the detail: ready=%v err=%v", ready, err)
	}
	followersReady("after they fetched the detail")
}
