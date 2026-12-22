//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// tiktokenVocabulary is a two-entry tiktoken vocabulary, the format the
// import endpoint stores as .tiktoken.
var tiktokenVocabulary = []byte("YQ== 0\nYg== 1\n")

// GWKS-796 on three native members: a tiktoken vocabulary imported on one
// member was never listed by its material pass (the scan took only .json),
// so no other member ever received it. Now, once a run names it, every
// member's full sync brings it to its artifact directory like a
// tokenizer.json (ADR 0120 decision 2.2, ADR 0148 decisions 1 and 4). This
// test fails on a tree without that decision.
func TestNativeAnImportedTiktokenReachesEveryMember(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	}
	publishSetupManifests(t, len(f.bundles), pass)
	var members materialSyncMembers
	imported := benchexec.TokenizerFiles{
		Dir:  filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts"),
		Keep: benchmarkTokenizerKeeper(memberdata.NewMaterials(clusterMaterialHolder{S: f.memberApp(&members, 0).matSvc(), Bundle: f.bundles[0].materialBundle()})),
	}
	name, err := imported.Store(ctx, tiktokenVocabulary, ".tiktoken")
	if err != nil {
		t.Fatalf("import on member 0: %v", err)
	}
	run := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "imported tiktoken", LoadOrigin: "server", TokenizerRef: "artifact://" + name, State: "pending"}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&run, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	everyMember := func() bool {
		for _, bundle := range f.bundles {
			got, err := os.ReadFile(filepath.Join(bundle.dataDir, "benchmark-artifacts", name))
			if err != nil || !bytes.Equal(got, tiktokenVocabulary) {
				return false
			}
		}
		return true
	}
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		for i, bundle := range f.bundles {
			got, err := os.ReadFile(filepath.Join(bundle.dataDir, "benchmark-artifacts", name))
			t.Errorf("member %d imported tiktoken after three full syncs: %q %v", i, got, err)
		}
		t.FailNow()
	}
}

// GWKS-796, ADR 0120 decision 2.3 on three native members: a tokenizer
// imported on member 0 is recorded as held there at once, and member 1,
// asked to run with it before any material pass, fetches it from member 0
// over the enrollment listener and opens its own copy. Once a run names it,
// every member's full sync puts it into its canonical copies (ADR 0148
// decisions 1 and 4); a holder that lost its copy or answers other bytes is
// then skipped for the next one, and when no holder answers with the bytes
// the run's tokenizer is not found, and nothing is written.
func TestNativeAMemberFetchesATokenizerItHasNotReceived(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	}
	publishSetupManifests(t, len(f.bundles), pass)
	var members materialSyncMembers
	files := func(i int) benchexec.TokenizerFiles {
		return benchexec.TokenizerFiles{
			Dir:  filepath.Join(f.bundles[i].dataDir, "benchmark-artifacts"),
			Keep: benchmarkTokenizerKeeper(memberdata.NewMaterials(clusterMaterialHolder{S: f.memberApp(&members, i).matSvc(), Bundle: f.bundles[i].materialBundle()})),
			Fetch: func(ctx context.Context, name string) ([]byte, error) {
				return fetchClusterBenchmarkTokenizer(ctx, f.stores[i], f.bundles[i], name, enrollmentNativeLog())
			},
		}
	}

	name, err := files(0).Store(ctx, tiktokenVocabulary, ".tiktoken")
	if err != nil {
		t.Fatalf("store on member 0: %v", err)
	}
	ref := "artifact://" + name
	path, err := files(1).Path(ctx, ref)
	if err != nil {
		t.Fatalf("member 1 resolving a tokenizer only member 0 holds: %v", err)
	}
	if want := filepath.Join(files(1).Dir, name); path != want {
		t.Fatalf("member 1 resolved %q, want its own copy %q", path, want)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, tiktokenVocabulary) {
		t.Fatalf("member 1 copy = %q, %v", got, err)
	}
	// An older upload's absolute path names member 0's directory; member 2
	// resolves it by name in its own (ADR 0120 decision 2.4).
	legacy := filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts", name)
	path, err = files(2).Path(ctx, legacy)
	if err != nil || path != filepath.Join(files(2).Dir, name) {
		t.Fatalf("member 2 resolving member 0's path = %q, %v", path, err)
	}

	// A run names the file: every member's full sync puts it into its
	// canonical copies and indexes it.
	run := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "imported tokenizer", LoadOrigin: "server", TokenizerRef: ref, State: "pending"}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&run, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	digest := tokenizerDigestOf(tiktokenVocabulary)
	replica := func(i int) string {
		return filepath.Join(f.bundles[i].dataDir, "material-replicas", digest[:2], digest)
	}
	everyCopy := func() bool {
		for i := range f.bundles {
			if _, err := os.Stat(replica(i)); err != nil {
				return false
			}
		}
		return true
	}
	if f.syncUntil(t, ctx, &members, 3, everyCopy) == 0 {
		for i := range f.bundles {
			if _, err := os.Stat(replica(i)); err != nil {
				t.Errorf("member %d holds no canonical copy after three full syncs: %v", i, err)
			}
		}
		t.FailNow()
	}
	// Member 0 lost its copy: member 2 skips it and fetches from member 1.
	if err := os.Remove(replica(0)); err != nil {
		t.Fatal(err)
	}
	consumer := filepath.Join(files(2).Dir, name)
	if err := os.Remove(consumer); err != nil {
		t.Fatal(err)
	}
	if path, err := files(2).Path(ctx, ref); err != nil || path != consumer {
		t.Fatalf("member 2 with member 0's copy gone = %q, %v", path, err)
	}
	// Member 1's copy now differs too: nobody answers with the bytes.
	if err := os.Chmod(replica(1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replica(1), []byte("YQ== 9\nYg== 9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(consumer); err != nil {
		t.Fatal(err)
	}
	if _, err := files(2).Path(ctx, ref); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("member 2 with no holder answering the bytes = %v, want not found", err)
	}
	if _, err := os.Stat(consumer); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused fetch wrote the file: %v", err)
	}
}

func tokenizerDigestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
