//go:build linux && dqlite

package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-782 on three native members: benchmark runs whose tokenizer is not a
// file the server keeps reach the replicated database. One is the bad row
// the create endpoint used to accept (a server-origin run naming a server
// path outside the artifact directory); the others are what the automatic
// tokenizer source writes every day (the target's engine, a node's own path).
// Before the fix each one failed every member's full pass and readiness
// proof, closing business on all three. Now none of them is material and no
// member closes, while a tokenizer uploaded to the artifact directory and
// named by a run still reaches every member through their full syncs. It is
// data (ADR 0148 decision 1): no pass publishes it, and a member that loses
// it fetches it again instead of closing.
func TestNativeTokenizerReferencesThatAreNotServerFilesCloseNoMember(t *testing.T) {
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

	// The file exists, on the server, outside the artifact directory: the
	// reproduction from the ticket.
	outside := filepath.Join(t.TempDir(), "tokenizer.json")
	if err := os.WriteFile(outside, []byte(`{"model":{"vocab":{"a":0}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runs := []store.BenchmarkRun{
		{TenantID: store.DefaultTenantID, Name: "typed server path", LoadOrigin: "server", TokenizerRef: outside, State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "typed server path behind the engine", LoadOrigin: "server", TokenizerRef: "engine:" + outside, State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "engine alone", LoadOrigin: "server", TokenizerRef: "engine:", State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "engine before a repository", LoadOrigin: "server", TokenizerRef: "engine:hf://org/model", State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "node path", LoadOrigin: "node-uuid", TokenizerRef: "/models/m/tokenizer.json", State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "engine before a node path", LoadOrigin: "node-uuid", TokenizerRef: "engine:/models/m/tokenizer.json", State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "malformed artifact name", LoadOrigin: "server", TokenizerRef: "artifact://../tokenizer-x.json", State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "node path shaped like a server upload", LoadOrigin: "node-uuid", TokenizerRef: "/srv/benchmark-artifacts/tokenizer-x.json", State: "pending"},
		{TenantID: store.DefaultTenantID, Name: "unclean server upload path", LoadOrigin: "server", TokenizerRef: filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts") + "/./tokenizer-x.json", State: "pending"},
	}
	for i := range runs {
		if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&runs[i], store.BenchmarkConflictStart); err != nil {
			t.Fatal(err)
		}
	}
	for i := range f.bundles {
		inventory, err := InspectRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i])
		if err != nil {
			t.Fatalf("member %d inventory with non-material tokenizer rows: %v", i, err)
		}
		if slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool { return file.Class == MaterialBenchmarkInput }) {
			t.Fatalf("member %d took a non-material tokenizer for benchmark input: %+v", i, inventory.Files)
		}
		if want := []uint{runs[0].ID, runs[1].ID, runs[6].ID, runs[8].ID}; !slices.Equal(inventory.UnmanagedTokenizerRuns, want) {
			t.Fatalf("member %d unmanaged server tokenizer runs = %v, want %v", i, inventory.UnmanagedTokenizerRuns, want)
		}
		if err := selfCheck(i); err != nil {
			t.Fatalf("member %d self-check with non-material tokenizer rows closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if err := pass(i, published[i]); err != nil {
			t.Fatalf("member %d pass with non-material tokenizer rows closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if got := pointer(i).Digest; got != published[i] {
			t.Fatalf("member %d republished for rows that name no material", i)
		}
	}
	// Every member's full sync with these rows closes nothing either.
	var members materialSyncMembers
	f.syncUntil(t, ctx, &members, 1, func() bool { return true })
	for i := range f.bundles {
		ready(i)
	}

	// An uploaded tokenizer is data: member 0 keeps it and a server-origin
	// run names it; no pass publishes it, and every member's full sync
	// brings it. The fixture's members have different data directories, so
	// the run names it the portable way (artifact://).
	body := []byte(`{"model":{"vocab":{"uploaded":0}}}`)
	files := benchexec.TokenizerFiles{
		Dir:  filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts"),
		Keep: benchmarkTokenizerKeeper(memberdata.NewMaterials(clusterMaterialHolder{S: f.memberApp(&members, 0).matSvc(), Bundle: f.bundles[0].materialBundle()})),
	}
	name, err := files.Store(ctx, body, ".json")
	if err != nil {
		t.Fatalf("upload on member 0: %v", err)
	}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "uploaded", LoadOrigin: "server", TokenizerRef: "artifact://" + name, State: "completed"}, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	if err := pass(0, published[0]); err != nil {
		t.Fatalf("source pass after an upload: %v", err)
	}
	if pointer(0).Digest != published[0] {
		t.Fatal("source published a manifest for an uploaded tokenizer")
	}
	everyMember := func() bool {
		for _, bundle := range f.bundles {
			got, err := os.ReadFile(filepath.Join(bundle.dataDir, "benchmark-artifacts", name))
			if err != nil || string(got) != string(body) {
				return false
			}
		}
		return true
	}
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		t.Fatal("not every member has the uploaded tokenizer after three full syncs")
	}
	for i := range f.bundles {
		ready(i)
		if err := selfCheck(i); err != nil {
			t.Fatalf("member %d self-check after the uploaded tokenizer reached every member: %v", i, err)
		}
	}

	// Narrowing what closes a member must not lose the file: member 0 loses
	// its file and its copy, which is no verdict on it, and its next full
	// sync fetches the file again from a member that holds it.
	digest := tokenizerDigestOf(body)
	for _, lost := range []string{filepath.Join(files.Dir, name), filepath.Join(f.bundles[0].dataDir, "material-replicas", digest[:2], digest)} {
		if err := os.Remove(lost); err != nil {
			t.Fatal(err)
		}
	}
	if err := selfCheck(0); err != nil {
		t.Fatalf("source self-check after losing the uploaded tokenizer: %v", err)
	}
	if err := pass(0, ""); err != nil && materialReplicationFailureInvalidates(err) {
		t.Fatalf("source pass after losing the uploaded tokenizer would close it: %v", err)
	}
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		t.Fatal("member 0 did not get its lost uploaded tokenizer back within three full syncs")
	}
	ready(0)
}
