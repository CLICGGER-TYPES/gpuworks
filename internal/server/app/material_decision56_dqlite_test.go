//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1098 (ADR 0148 decisions 5 & 6): When a managed benchmark tokenizer
// exists only on one member and that member shuts down permanently:
//  1. Other members keep passing trust-root replication and stay eligible to serve.
//  2. The missing tokenizer is surfaced in member self-report (/api/v1/healthz
//     via memberMaterialsAnswer), enrollment observation (/_cluster/materials),
//     Prometheus metrics, and structured appeared/cleared logs.
//  3. A server-load benchmark run referencing that tokenizer retries across
//     2 full sync intervals and fails cleanly with BENCHMARK_TOKENIZER_UNAVAILABLE
//     (params.tokenizer_ref) without rewriting run.TokenizerRef.
//  4. Once the tokenizer is restored/re-uploaded, the next pass logs
//     "material gap cleared" and clears the reported gap.
func TestNativePermanentlyMissingTokenizerFailsRunWithCodedErrorWhileClusterKeepsServing(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	var members materialSyncMembers

	member2 := b.memberApp(&members, 2)
	member2.enrollment = &enrollmentServer{materialReceiver: b.receivers[2]}
	var logBuf bytes.Buffer
	member1 := b.memberApp(&members, 1)
	member1.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	member1.enrollment = &enrollmentServer{materialReceiver: b.receivers[1]}
	member1.ha = &memberRuntime{bundle: b.bundles[1]}
	member1.currentMaterialCompletion().setInterval(20 * time.Millisecond)

	// Follower member 2 writes and keeps a managed benchmark tokenizer, then
	// creates a benchmark run row referencing it.
	raw := []byte(`{"version":"1.0","model":{"type":"WordLevel","vocab":{"hello":0,"world":1},"unk_token":"hello"}}`)
	file := benchexec.TokenizerName(raw, ".json")
	ref := benchrun.ArtifactTokenizerRef(file)
	digest := tokenizerDigestOf(raw)
	tokPath2 := filepath.Join(b.bundles[2].dataDir, "benchmark-artifacts", "tokenizers", file)
	if err := os.MkdirAll(filepath.Dir(tokPath2), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokPath2, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m2Materials := memberdata.NewMaterials(clusterMaterialHolder{a: member2, bundle: b.bundles[2]})
	if _, err := m2Materials.Keep(ctx, memberdata.ClassBenchmarkInput, memberdata.Content{
		Path: tokPath2, Name: file, SHA256: digest, Size: int64(len(raw)),
	}); err != nil {
		t.Fatalf("member 2 keep tokenizer: %v", err)
	}
	run, err := b.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name:         "gwks-1098-missing-tokenizer",
		TargetKind:   "external",
		BaseURL:      "http://127.0.0.1:18000",
		Model:        "demo",
		LoadOrigin:   "server",
		Mode:         "grid",
		State:        "running",
		TokenizerRef: ref,
		Dataset:      `{"kind":"random","input_tokens":8,"output_tokens":4}`,
		Search:       `{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1}`,
	}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatalf("create benchmark run: %v", err)
	}

	// Member 2 (the sole holder) is permanently gone before member 0 or 1 ever
	// replicates the tokenizer; leader member 0 and follower member 1 still form
	// the live majority.
	b.set(&b.down, 2, true)

	// Remaining members run full sync: trust-root passes succeed (cluster stays
	// serving), while the missing tokenizer is tracked as a visible gap.
	if err := b.fullSync(t, ctx, &members, 0); err != nil {
		t.Fatalf("member 0 trust-root pass failed when data-tier tokenizer holder died: %v", err)
	}
	if err := b.fullSync(t, ctx, &members, 1); err != nil {
		t.Fatalf("member 1 trust-root pass failed when data-tier tokenizer holder died: %v", err)
	}

	if !strings.Contains(logBuf.String(), `msg="material gap appeared"`) || !strings.Contains(logBuf.String(), `class=benchmark-input`) {
		t.Fatalf("expected structured gap appeared log, got:\n%s", logBuf.String())
	}
	ans := member1.memberMaterialsAnswer(time.Now())
	if ans == nil || ans.Missing["benchmark-input"].Count != 1 {
		t.Fatalf("memberMaterialsAnswer = %+v, want benchmark-input missing count 1", ans)
	}
	obs := member1.memberMaterialsObservation(time.Now())
	if obs == nil || obs.Missing["benchmark-input"].Count != 1 {
		t.Fatalf("memberMaterialsObservation = %+v, want benchmark-input missing count 1", obs)
	}
	var prom bytes.Buffer
	if err := member1.writeMaterialPrometheusMetrics(&prom, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prom.String(), `gpuworks_cluster_material_missing{class="benchmark-input"} 1`) ||
		!strings.Contains(prom.String(), `gpuworks_cluster_material_missing_oldest_seconds{class="benchmark-input"}`) {
		t.Fatalf("prometheus metrics missing benchmark-input gauge:\n%s", prom.String())
	}

	// Execute the server-load benchmark run on member 1: it retries across
	// 2 full sync intervals and fails cleanly with BENCHMARK_TOKENIZER_UNAVAILABLE.
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	var fetchCalls atomic.Int32
	tokDir1 := filepath.Join(b.bundles[1].dataDir, "benchmark-artifacts", "tokenizers")
	tokFiles := benchexec.TokenizerFiles{
		Dir:           tokDir1,
		RetryInterval: 10 * time.Millisecond,
		Fetch: func(fetchCtx context.Context, name string) ([]byte, error) {
			fetchCalls.Add(1)
			// Invalidate negative cache between sync intervals so each interval probes peers fresh.
			member1.currentMaterialCompletion().fetchGuard.Invalidate(digest)
			return member1.fetchBenchmarkTokenizer(fetchCtx, name)
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	exec := benchexec.New(benchexec.Deps{
		ArtifactDir: filepath.Join(b.bundles[1].dataDir, "benchmark-artifacts"),
		Tokenizers:  tokFiles,
	})
	var statuses []proto.BenchmarkStatus
	benchrun.Execute(ctx, benchrun.Run{
		ID:            run.ID,
		Model:         run.Model,
		Mode:          run.Mode,
		Dataset:       json.RawMessage(run.Dataset),
		Search:        json.RawMessage(run.Search),
		TokenizerRef:  run.TokenizerRef,
		TokenizerFile: func(runCtx context.Context, r string) (string, error) { return tokFiles.PathForRun(runCtx, r) },
	}, benchrun.Hooks{
		Report: func(st proto.BenchmarkStatus) { statuses = append(statuses, st) },
		Warn:   func(string) {},
	})
	_ = exec
	if targetHits.Load() != 0 {
		t.Fatalf("target hit %d times, want 0", targetHits.Load())
	}
	if fetchCalls.Load() != 3 {
		t.Fatalf("fetchCalls = %d, want 3 (initial + 2 sync intervals)", fetchCalls.Load())
	}
	if len(statuses) == 0 {
		t.Fatal("expected terminal failed status")
	}
	last := statuses[len(statuses)-1]
	if last.State != "failed" || last.Code != messages.ErrorBenchmarkTokenizerUnavailable || last.Params["tokenizer_ref"] != ref {
		t.Fatalf("terminal status = %+v, want failed %s with tokenizer_ref=%q", last, messages.ErrorBenchmarkTokenizerUnavailable, ref)
	}
	storedRun, err := b.stores[1].GetBenchmarkRun(run.ID)
	if err != nil || storedRun.TokenizerRef != ref {
		t.Fatalf("stored run TokenizerRef = %q (%v), want unchanged %q", storedRun.TokenizerRef, err, ref)
	}

	// Restore the tokenizer on member 1 -> next completion logs "material gap cleared"
	// and clears the reported gap.
	tokPath1 := filepath.Join(tokDir1, file)
	if err := os.MkdirAll(filepath.Dir(tokPath1), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokPath1, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m1Materials := memberdata.NewMaterials(clusterMaterialHolder{a: member1, bundle: b.bundles[1]})
	if _, err := m1Materials.Keep(ctx, memberdata.ClassBenchmarkInput, memberdata.Content{
		Path: tokPath1, Name: file, SHA256: digest, Size: int64(len(raw)),
	}); err != nil {
		t.Fatalf("member 1 keep restored tokenizer: %v", err)
	}
	if err := b.fullSync(t, ctx, &members, 1); err != nil {
		t.Fatalf("member 1 fullSync after restore: %v", err)
	}
	if !strings.Contains(logBuf.String(), `msg="material gap cleared"`) {
		t.Fatalf("expected structured gap cleared log, got:\n%s", logBuf.String())
	}
	if ans := member1.memberMaterialsAnswer(time.Now()); ans != nil {
		t.Fatalf("memberMaterialsAnswer after restore = %+v, want nil", ans)
	}
}

// Offline-image reads stream directly from a holder without waiting for a full
// local download, enforce the per-read idle deadline, and answer retryable 503
// MATERIAL_NOT_ON_THIS_MEMBER when no holder answers (ADR 0148 decision 5).
func TestNativeOfflineImageStreamsDirectlyFromHolderWithoutFullDownload(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	var members materialSyncMembers

	member0 := b.memberApp(&members, 0)
	member0.enrollment = &enrollmentServer{materialReceiver: b.receivers[0]}
	member1 := b.memberApp(&members, 1)
	member1.enrollment = &enrollmentServer{materialReceiver: b.receivers[1]}
	member1.ha = &memberRuntime{bundle: b.bundles[1]}
	m1Materials := memberdata.NewMaterials(clusterMaterialHolder{a: member1, bundle: b.bundles[1]})

	chunk1 := []byte("offline-image-chunk-one-")
	chunk2 := []byte("offline-image-chunk-two")
	full := append(append([]byte(nil), chunk1...), chunk2...)
	digest := tokenizerDigestOf(full)

	srcPath := filepath.Join(b.bundles[0].dataDir, "offline-images", digest+".tar")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, full, 0o600); err != nil {
		t.Fatal(err)
	}
	m0Materials := memberdata.NewMaterials(clusterMaterialHolder{a: member0, bundle: b.bundles[0]})
	if _, err := m0Materials.Keep(ctx, memberdata.ClassOfflineImage, memberdata.Content{
		Path: srcPath, Name: digest + ".tar", SHA256: digest, Size: int64(len(full)),
	}); err != nil {
		t.Fatalf("member 0 keep offline image: %v", err)
	}

	// Intercept member 0's GET for this digest so chunk 2 is held behind a gate.
	var gateMu sync.Mutex
	gate := make(chan struct{})
	stall := false
	origIntercept := b.candidateGrantFixture.intercept
	b.candidateGrantFixture.mu.Lock()
	b.candidateGrantFixture.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
		if index == 0 && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+digest) {
			gateMu.Lock()
			myGate := gate
			myStall := stall
			gateMu.Unlock()
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("X-Gpuworks-Material-Member", fmt.Sprint(b.member(0)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(chunk1)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if myStall {
				<-r.Context().Done()
				return true
			}
			select {
			case <-myGate:
				_, _ = w.Write(chunk2)
			case <-r.Context().Done():
			}
			return true
		}
		if origIntercept != nil {
			return origIntercept(index, w, r)
		}
		return false
	}
	b.candidateGrantFixture.mu.Unlock()

	// 1. Streaming proof: member 1 reads chunk 1 BEFORE member 0 sends chunk 2.
	stream, _, err := openOfflineImageStream(ctx, m1Materials, digest, int64(len(full)), memberdata.StreamTimeouts{
		Connect: 5 * time.Second, FirstByte: 5 * time.Second, Idle: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("openOfflineImageStream: %v", err)
	}
	buf := make([]byte, len(chunk1))
	if _, err := io.ReadFull(stream, buf); err != nil {
		t.Fatalf("read first chunk while holder still holding chunk 2: %v", err)
	}
	if !bytes.Equal(buf, chunk1) {
		t.Fatalf("first chunk = %q, want %q", buf, chunk1)
	}
	// Release chunk 2 and verify remainder completes cleanly.
	close(gate)
	rest, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || !bytes.Equal(rest, chunk2) {
		t.Fatalf("second chunk = %q (%v), want %q", rest, err, chunk2)
	}
	// Verify member 1 did NOT write a full local canonical copy during streaming.
	if _, err := os.Stat(b.canonical(1, digest)); !os.IsNotExist(err) {
		t.Fatalf("streaming wrote a local canonical copy on member 1: err=%v", err)
	}

	// 2. Idle timeout proof: holder stalls after chunk 1 -> Read returns deadline error promptly.
	gateMu.Lock()
	stall = true
	gateMu.Unlock()
	stream2, _, err := openOfflineImageStream(ctx, m1Materials, digest, int64(len(full)), memberdata.StreamTimeouts{
		Connect: 5 * time.Second, FirstByte: 5 * time.Second, Idle: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("openOfflineImageStream (stall case): %v", err)
	}
	first := make([]byte, len(chunk1))
	if _, err := io.ReadFull(stream2, first); err != nil {
		t.Fatalf("read chunk 1 before stall: %v", err)
	}
	start := time.Now()
	_, stallErr := io.ReadAll(stream2)
	_ = stream2.Close()
	if stallErr == nil {
		t.Fatal("expected idle timeout error when holder stalled mid-stream")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("idle timeout took %v, want ~150ms", elapsed)
	}

	// 3. No holder answers: member 0 goes down -> 503 MATERIAL_NOT_ON_THIS_MEMBER.
	b.set(&b.down, 0, true)
	b.candidateGrantFixture.mu.Lock()
	b.candidateGrantFixture.intercept = origIntercept
	b.candidateGrantFixture.mu.Unlock()
	_, _, missErr := openOfflineImageStream(ctx, m1Materials, digest, int64(len(full)), memberdata.StreamTimeouts{
		Connect: time.Second, FirstByte: time.Second, Idle: time.Second,
	})
	var refusal *messages.Refusal
	if !errors.As(missErr, &refusal) || refusal.Code() != messages.ErrorMaterialNotOnThisMember ||
		refusal.Params()["class"] != string(memberdata.ClassOfflineImage) || refusal.Params()["digest"] != digest {
		t.Fatalf("offline-image miss err = %v, want MATERIAL_NOT_ON_THIS_MEMBER", missErr)
	}
}

// cluster-status, /_cluster/materials, and ClusterObservation carry visible
// material gaps without changing readiness, fault tolerance, shortfall, or
// overall verdict (ADR 0148 decision 6).
func TestStatusMaterialsAndClusterObservationDoNotChangeVerdicts(t *testing.T) {
	if !listenerObservationPath(enrollment.ClusterMaterialsPath) {
		t.Fatalf("listenerObservationPath(%q) = false, want true", enrollment.ClusterMaterialsPath)
	}

	// Handler serves literal JSON wire format.
	a := &App{}
	now := time.Now()
	a.currentMaterialCompletion().gaps.Observe(now.Add(-90*time.Second), []materialsync.GapObservation{
		{Class: memberdata.ClassBenchmarkInput, Path: "tok.json", Key: "k1"},
	})
	stab := a.currentMaterialStability()
	for i := 1; i <= materialUnstablePasses; i++ {
		stab.begin()
		stab.judge(map[string]materialScanFacts{
			"master.key": {digest: strings.Repeat(string(rune('0'+i)), 64), size: int64(i)},
		})
	}
	report := a.memberMaterialsObservation(now)
	if report == nil || report.Missing["benchmark-input"].Count != 1 || report.Missing["benchmark-input"].OldestSeconds < 89 || report.Unstable["master-secret"] != 1 {
		t.Fatalf("memberMaterialsObservation = %+v", report)
	}
	wireBytes, err := json.Marshal(enrollment.ClusterMaterialsResponse{Materials: report})
	if err != nil {
		t.Fatal(err)
	}
	if wantWire := `{"materials":{"missing":{"benchmark-input":{"count":1,"oldest_seconds":90}},"material_unstable":{"master-secret":1}}}`; string(wireBytes) != wantWire {
		t.Fatalf("wire JSON = %s, want %s", wireBytes, wantWire)
	}

	// Quiet cluster prints "Materials: complete".
	quiet := clusterStatus{
		id: 1, address: "10.0.0.1:9001",
		materialGaps: statusMaterials{report: &enrollment.ClusterMemberMaterials{}},
		peers:        []statusPeer{{id: 2, address: "10.0.0.2:9001", materialGaps: statusMaterials{report: &enrollment.ClusterMemberMaterials{}}}},
	}
	var quietOut strings.Builder
	quiet.formatMaterials(&quietOut)
	if strings.TrimSpace(quietOut.String()) != "Materials: complete" {
		t.Fatalf("quiet formatMaterials = %q, want 'Materials: complete'", quietOut.String())
	}

	// Degraded cluster reports per-member gaps without changing fault tolerance / verdict.
	degraded := clusterStatus{
		id: 1, address: "10.0.0.1:9001", role: "voter", database: "open",
		materialGaps: statusMaterials{report: &enrollment.ClusterMemberMaterials{
			Missing:  map[string]enrollment.ClusterMaterialMissing{"benchmark-input": {Count: 2, OldestSeconds: 120}},
			Unstable: map[string]int{"trust-root": 1},
		}},
		peers: []statusPeer{
			{id: 2, address: "10.0.0.2:9001", database: "open", materialGaps: statusMaterials{report: &enrollment.ClusterMemberMaterials{}}},
			{id: 3, address: "10.0.0.3:9001", database: "open", materialGaps: statusMaterials{unknown: "no answer"}},
		},
	}
	var degOut strings.Builder
	degraded.formatMaterials(&degOut)
	for _, wantSub := range []string{
		"Materials:",
		"1 10.0.0.1:9001: missing benchmark-input=2 (oldest 120s); material_unstable trust-root=1",
		"2 10.0.0.2:9001: complete",
		"3 10.0.0.3:9001: unknown (no answer)",
	} {
		if !strings.Contains(degOut.String(), wantSub) {
			t.Fatalf("degraded formatMaterials missing %q:\n%s", wantSub, degOut.String())
		}
	}
	gotObs := materialsOf(degraded.materialGaps)
	if gotObs == nil || gotObs.Missing["benchmark-input"].Count != 2 || gotObs.Missing["benchmark-input"].OldestSeconds != 120 || gotObs.Unstable["trust-root"] != 1 {
		t.Fatalf("materialsOf = %+v", gotObs)
	}
}
