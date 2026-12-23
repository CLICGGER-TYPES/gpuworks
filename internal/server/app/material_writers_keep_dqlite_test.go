//go:build linux && dqlite

package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// GWKS-1173, ADR 0148 decision 4: every single-file data-tier writer
// (benchmark tokenizer, model logo, server-driven benchmark detail, and
// agent-driven benchmark detail) registers its file through
// memberdata.Materials.Keep before committing any reference. Immediately after
// writing on member 0 — before member 0's next full sync — the canonical copy
// and replica index row exist, and member 2 fetches the bytes from member 0
// under its Keep grace.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,linux -count=1 -run TestNativeDataTierWritersKeepFilesForImmediateFetchByAnotherMember ./internal/server/app
func TestNativeDataTierWritersKeepFilesForImmediateFetchByAnotherMember(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	var members materialSyncMembers
	writerApp := b.memberApp(&members, 0)
	readerApp := b.memberApp(&members, 2)
	// Deliberately leave writerApp.enrollment nil — as on an assembled
	// business generation that only borrows lentMaterial — to verify Keep works
	// without owning the enrollment server.
	m0 := memberdata.NewMaterials(clusterMaterialHolder{S: (writerApp).matSvc(), Bundle: b.bundles[0].materialBundle()})
	m2 := memberdata.NewMaterials(clusterMaterialHolder{S: (readerApp).matSvc(), Bundle: b.bundles[2].materialBundle()})

	assertHeldAndIndexed := func(t *testing.T, digest string, want []byte) {
		t.Helper()
		if raw, err := os.ReadFile(b.canonical(0, digest)); err != nil || !bytes.Equal(raw, want) {
			t.Fatalf("canonical copy on writer missing or mismatch: len=%d err=%v", len(raw), err)
		}
		holders, err := b.stores[2].MaterialHoldersWithPrefix(ctx, digest)
		if err != nil || !slices.ContainsFunc(holders, func(h store.MaterialHolder) bool { return h.MemberID == b.member(0) }) {
			t.Fatalf("writer member %d not indexed as holder on member 2: holders=%+v err=%v", b.member(0), holders, err)
		}
	}

	t.Run("benchmark tokenizer", func(t *testing.T) {
		body := []byte(`{"model":{"vocab":{"kept-now":0}},"added_tokens":[]}`)
		digest := tokenizerDigestOf(body)
		writerFiles := benchexec.TokenizerFiles{
			Dir:  filepath.Join(b.bundles[0].dataDir, benchexec.DetailArtifactDirName),
			Keep: benchmarkTokenizerKeeper(m0),
		}
		name, err := writerFiles.Store(ctx, body, ".json")
		if err != nil {
			t.Fatalf("store tokenizer on member 0: %v", err)
		}
		assertHeldAndIndexed(t, digest, body)

		readerFiles := benchexec.TokenizerFiles{
			Dir: filepath.Join(b.bundles[2].dataDir, benchexec.DetailArtifactDirName),
			Fetch: func(fetchCtx context.Context, asked string) ([]byte, error) {
				return fetchClusterBenchmarkTokenizer(fetchCtx, b.stores[2], b.bundles[2], asked, enrollmentNativeLog())
			},
		}
		gotPath, err := readerFiles.Path(ctx, "artifact://"+name)
		if err != nil {
			t.Fatalf("member 2 immediate fetch of tokenizer %s: %v", name, err)
		}
		if got, err := os.ReadFile(gotPath); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("member 2 tokenizer copy mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("model logo", func(t *testing.T) {
		body := []byte("\x89PNG\r\n\x1a\nimmediate-logo-fetch")
		digest := tokenizerDigestOf(body)
		name := digest + ".png"
		logoDir0 := filepath.Join(b.bundles[0].dataDir, "model-logos")
		if err := os.MkdirAll(logoDir0, 0o750); err != nil {
			t.Fatal(err)
		}
		logoPath0 := filepath.Join(logoDir0, name)
		if err := os.WriteFile(logoPath0, body, 0o644); err != nil {
			t.Fatal(err)
		}
		hooks0 := modelLogoHooks(logoDir0, m0)
		if err := hooks0.Keep(ctx, digest, logoPath0, int64(len(body))); err != nil {
			t.Fatalf("keep model logo on member 0: %v", err)
		}
		if _, err := b.stores[0].UpsertModel(&store.Model{
			Source: "modelscope", SourceID: "acme/kept-logo", Revision: "main", Name: "kept-logo", LogoPath: name,
		}); err != nil {
			t.Fatal(err)
		}
		assertHeldAndIndexed(t, digest, body)

		logoDir2 := filepath.Join(b.bundles[2].dataDir, "model-logos")
		if err := os.MkdirAll(logoDir2, 0o750); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(logoDir2, name)
		hooks2 := modelLogoHooks(logoDir2, m2)
		if err := hooks2.Fetch(ctx, digest, target); err != nil {
			t.Fatalf("member 2 immediate fetch of model logo %s: %v", name, err)
		}
		if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("member 2 logo mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("server-driven benchmark detail", func(t *testing.T) {
		run, err := b.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
			Name: "server-kept-detail", LoadOrigin: "server", KeepDetail: true, State: "running",
		}, store.BenchmarkConflictStart)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.stores[0].InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{
			RunID: run.ID, Seq: 1, State: "done",
		}); err != nil {
			t.Fatal(err)
		}
		artDir0 := filepath.Join(b.bundles[0].dataDir, benchexec.DetailArtifactDirName)
		dw, err := benchexec.NewDetailWriter(artDir0, run.ID, 1, true, 1)
		if err != nil {
			t.Fatal(err)
		}
		dw.Add(loadgen.Result{Text: "server-origin record"})
		ref, err := dw.CloseKept(ctx, m0)
		if err != nil {
			t.Fatalf("CloseKept on member 0: %v", err)
		}
		if !benchexec.IsPublishedDetailName(ref) || strings.HasPrefix(ref, memberdata.RefScheme) || filepath.Base(ref) != ref {
			t.Fatalf("detail ref = %q, want plain published filename", ref)
		}
		if err := b.stores[0].SetBenchmarkPointDetail(run.TenantID, run.ID, 1, ref); err != nil {
			t.Fatal(err)
		}
		digest, ok := benchexec.PublishedDetailDigest(ref)
		if !ok {
			t.Fatalf("digest missing from %q", ref)
		}
		wantBytes, err := os.ReadFile(filepath.Join(artDir0, ref))
		if err != nil {
			t.Fatal(err)
		}
		assertHeldAndIndexed(t, digest, wantBytes)

		artDir2 := filepath.Join(b.bundles[2].dataDir, benchexec.DetailArtifactDirName)
		if err := os.MkdirAll(artDir2, 0o750); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(artDir2, ref)
		fetchDetail := benchmarkDetailFetcher(m2)
		if err := fetchDetail(ctx, ref, digest, target); err != nil {
			t.Fatalf("member 2 immediate fetch of server detail %s: %v", ref, err)
		}
		if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, wantBytes) {
			t.Fatalf("member 2 server detail mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("agent-driven benchmark detail", func(t *testing.T) {
		const agentUUID = "node-agent-kept-detail"
		run, err := b.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
			Name: "agent-kept-detail", LoadOrigin: agentUUID, KeepDetail: true, State: "running",
		}, store.BenchmarkConflictStart)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.stores[0].InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{
			RunID: run.ID, Seq: 1, State: "done",
		}); err != nil {
			t.Fatal(err)
		}
		artDir0 := filepath.Join(b.bundles[0].dataDir, benchexec.DetailArtifactDirName)
		sink := newAgentBenchmarkDetailSink(artDir0, b.stores[0], m0, enrollmentNativeLog())
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write([]byte("{\"run_id\":1,\"point_seq\":1,\"status\":200}\n")); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		sink.Handle(agentUUID, proto.BenchmarkStatus{
			ID: run.ID, PointIndex: 1, DetailSeq: 0, DetailChunk: buf.Bytes(), DetailFinal: true,
		})
		point, err := b.stores[0].GetBenchmarkPoint(run.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		ref := point.DetailPath
		if !benchexec.IsPublishedDetailName(ref) || strings.HasPrefix(ref, memberdata.RefScheme) || filepath.Base(ref) != ref {
			t.Fatalf("agent detail ref = %q, want plain published filename", ref)
		}
		digest, ok := benchexec.PublishedDetailDigest(ref)
		if !ok {
			t.Fatalf("digest missing from %q", ref)
		}
		wantBytes, err := os.ReadFile(filepath.Join(artDir0, ref))
		if err != nil {
			t.Fatal(err)
		}
		assertHeldAndIndexed(t, digest, wantBytes)

		artDir2 := filepath.Join(b.bundles[2].dataDir, benchexec.DetailArtifactDirName)
		if err := os.MkdirAll(artDir2, 0o750); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(artDir2, ref)
		fetchDetail := benchmarkDetailFetcher(m2)
		if err := fetchDetail(ctx, ref, digest, target); err != nil {
			t.Fatalf("member 2 immediate fetch of agent detail %s: %v", ref, err)
		}
		if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, wantBytes) {
			t.Fatalf("member 2 agent detail mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("borrowed business generation keeps into closed member holders", func(t *testing.T) {
		// Mirror a business generation App (r.borrowed == true): enrollment is
		// nil and lentMaterial borrows the closed member's materialPointers.
		borrowedApp := &App{
			cfg:   Config{DataDir: b.bundles[0].dataDir},
			store: b.stores[0],
			log:   enrollmentNativeLog(),
		}
		borrowedApp.materials.Lent = writerApp.materialPointers()
		borrowedMaterials := memberdata.NewMaterials(clusterMaterialHolder{S: (borrowedApp).matSvc(), Bundle: b.bundles[0].materialBundle()})
		body := []byte("\x89PNG\r\n\x1a\nborrowed-generation-logo")
		digest := tokenizerDigestOf(body)
		name := digest + ".png"
		logoDir0 := filepath.Join(b.bundles[0].dataDir, "model-logos")
		if err := os.MkdirAll(logoDir0, 0o750); err != nil {
			t.Fatal(err)
		}
		logoPath0 := filepath.Join(logoDir0, name)
		if err := os.WriteFile(logoPath0, body, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := borrowedMaterials.Keep(ctx, memberdata.ClassModelLogo, memberdata.Content{
			Path: logoPath0, SHA256: digest, Size: int64(len(body)), Name: name,
		}); err != nil {
			t.Fatalf("Keep on borrowed business generation App: %v", err)
		}
		assertHeldAndIndexed(t, digest, body)
		target := filepath.Join(t.TempDir(), name)
		if err := m2.Fetch(ctx, memberdata.Ref{Class: memberdata.ClassModelLogo, Name: name, SHA256: digest}, target); err != nil {
			t.Fatalf("member 2 fetch after borrowed generation Keep: %v", err)
		}
		if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("member 2 fetched mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("symlink is refused without copying or indexing", func(t *testing.T) {
		body := []byte("\x89PNG\r\n\x1a\nsymlink-target-logo")
		digest := tokenizerDigestOf(body)
		name := digest + ".png"
		outside := filepath.Join(t.TempDir(), "outside.png")
		if err := os.WriteFile(outside, body, 0o644); err != nil {
			t.Fatal(err)
		}
		logoDir0 := filepath.Join(b.bundles[0].dataDir, "model-logos")
		if err := os.MkdirAll(logoDir0, 0o750); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(logoDir0, name)
		if err := os.Symlink(outside, linkPath); err != nil {
			t.Fatal(err)
		}
		if _, err := m0.Keep(ctx, memberdata.ClassModelLogo, memberdata.Content{
			Path: linkPath, SHA256: digest, Size: int64(len(body)), Name: name,
		}); err == nil {
			t.Fatal("Materials.Keep accepted a symlink to a regular file")
		}
		if _, err := os.Lstat(b.canonical(0, digest)); !os.IsNotExist(err) {
			t.Fatalf("refused symlink wrote canonical copy: %v", err)
		}
		if holders, err := b.stores[2].MaterialHoldersWithPrefix(ctx, digest); err != nil || len(holders) != 0 {
			t.Fatalf("refused symlink indexed holder: holders=%+v err=%v", holders, err)
		}
	})
}
