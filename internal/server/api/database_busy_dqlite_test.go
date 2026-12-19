//go:build linux && dqlite

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1029: while a writer holds the replicated writer admission slot on the
// ordinary SQL pool:
//   - authenticated read-only endpoints (logs search, metrics query, usage
//     report, kube/slurm reads) complete immediately on the dedicated read
//     pool without queueing behind acquireWriter (including an unprimed
//     platform token whose best-effort last_used_at write is short-bounded);
//   - session-authenticated read-only POST routes (such as /auth/activity)
//     still succeed when best-effort session renewal is refused (ADR 0147
//     decision 10.1);
//   - real write requests (both session- and platform-token-authenticated)
//     whose pre-work wait hits W fail fast with retryable 503
//     CLUSTER_DATABASE_BUSY and Retry-After: 2 (ADR 0147 decisions 3 A & 4).
func TestNativeReadRoutesBypassHeldWriterAndWritesFailFastWithDatabaseBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := store.OpenRuntimeWith(ctx, dbPath, bus.New(), store.OpenOptions{Backend: store.ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	signer, err := auth.NewTokenSigner("0123456789abcdef0123456789abcdef", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bearer, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "admin", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	var adminUser store.User
	if err := st.DB().Where("username = ?", "admin").First(&adminUser).Error; err != nil {
		t.Fatal(err)
	}
	// Deliberately leave this platform token unprimed so its first use triggers
	// the best-effort last_used_at write while the writer is held.
	platformToken, _, err := st.InTenant(store.DefaultTenantID).CreatePlatformToken(adminUser.ID, "busy-test", store.PlatformTokenWrite, nil)
	if err != nil {
		t.Fatal(err)
	}
	dep := &store.Deployment{TenantID: store.DefaultTenantID, Name: "busy-dep", ServedName: "busy-dep", Engine: "vllm", State: store.DeployActive}
	if err := st.DB().Create(dep).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateKubeCluster(store.KubeCluster{Name: "k1", Namespace: "gpuworks-system", ServerURL: "https://ctrl.example"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSlurmCluster(store.SlurmCluster{Name: "s1", ServerURL: "https://ctrl.example"}); err != nil {
		t.Fatal(err)
	}

	router := Router(Deps{
		Store:      st,
		AuthSigner: signer,
		LogsSearch: func(context.Context, LogsFilter) (LogsPage, error) {
			return LogsPage{Items: []LogEntry{}}, nil
		},
		MetricsQuery: func(context.Context, string, map[string]string, int64, int64, int64) (MetricsAnswer, error) {
			return MetricsAnswer{Series: []dto.MonitorSeries{}}, nil
		},
	})

	// Hold the replicated writer admission slot on the ordinary SQL pool.
	rawSQL, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	held, err := cluster.BeginWriterTransaction(ctx, rawSQL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()

	// 1. Authenticated read-only requests must NOT queue behind acquireWriter.
	readCases := []struct {
		name   string
		method string
		path   string
		token  string
		want   int
	}{
		{name: "logs search (session)", method: http.MethodGet, path: "/api/v1/logs/search", token: bearer, want: http.StatusOK},
		{name: "metrics query (session)", method: http.MethodGet, path: "/api/v1/metrics/query?metric=gpuworks_gpu_utilization", token: bearer, want: http.StatusOK},
		{name: "usage report (session)", method: http.MethodGet, path: "/api/v1/usage-report", token: bearer, want: http.StatusOK},
		{name: "kube clusters (session)", method: http.MethodGet, path: "/api/v1/kube/clusters", token: bearer, want: http.StatusOK},
		{name: "slurm clusters (session)", method: http.MethodGet, path: "/api/v1/slurm/clusters", token: bearer, want: http.StatusOK},
		{name: "logs search (unprimed platform token)", method: http.MethodGet, path: "/api/v1/logs/search", token: platformToken, want: http.StatusOK},
		{name: "read-only POST with refused session renewal", method: http.MethodPost, path: "/api/v1/auth/activity", token: bearer, want: http.StatusNoContent},
	}
	for _, tc := range readCases {
		t.Run("read "+tc.name, func(t *testing.T) {
			reqCtx, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			req := httptest.NewRequest(tc.method, tc.path, nil).WithContext(reqCtx)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			started := time.Now()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%s %s while writer held: status=%d body=%s, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.want)
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("%s %s took %s while writer held; expected fast read", tc.method, tc.path, elapsed)
			}
		})
	}

	// 2. Real write requests hitting the held writer fail fast at AdmissionWait
	//    with coded retryable 503 CLUSTER_DATABASE_BUSY + Retry-After: 2.
	writeCases := []struct {
		name   string
		method string
		path   string
		token  string
	}{
		{name: "session write route", method: http.MethodDelete, path: fmt.Sprintf("/api/v1/deployments/%d", dep.ID), token: bearer},
		{name: "platform token write route", method: http.MethodDelete, path: fmt.Sprintf("/api/v1/deployments/%d", dep.ID), token: platformToken},
	}
	for _, tc := range writeCases {
		t.Run("write "+tc.name, func(t *testing.T) {
			// Narrow AdmissionWait below the 5 s default so the test stays fast
			// while still exercising answerScope's WithAdmissionWait path.
			reqCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
			req := httptest.NewRequest(tc.method, tc.path, nil).WithContext(reqCtx)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			started := time.Now()
			router.ServeHTTP(rec, req)
			elapsed := time.Since(started)

			assertDatabaseBusyResponse(t, rec, 200)
			if elapsed > 2*time.Second {
				t.Fatalf("write took %s, want fast fail near 250ms", elapsed)
			}
		})
	}
}

// When all connections of the replicated pool are checked out without holding
// writer admission, a request fails fast at AdmissionWait with 503
// CLUSTER_DATABASE_BUSY instead of hanging indefinitely inside
// database/sql.DB.conn (ADR 0147 decision 4).
func TestNativeSaturatedPoolReturnsDatabaseBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := store.OpenRuntimeWith(ctx, dbPath, bus.New(), store.OpenOptions{Backend: store.ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	signer, err := auth.NewTokenSigner("0123456789abcdef0123456789abcdef", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bearer, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "admin", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	dep := &store.Deployment{TenantID: store.DefaultTenantID, Name: "sat-dep", ServedName: "sat-dep", Engine: "vllm", State: store.DeployActive}
	if err := st.DB().Create(dep).Error; err != nil {
		t.Fatal(err)
	}
	router := Router(Deps{Store: st, AuthSigner: signer})

	// Saturate all connections of the ordinary SQL pool (MaxOpenConns=4)
	// without taking writer admission, and verify a write fails fast at
	// pool_conn wait.
	rawSQL, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	maxConns := rawSQL.Stats().MaxOpenConnections
	held := make([]*sql.Conn, 0, maxConns)
	for i := 0; i < maxConns; i++ {
		c, err := rawSQL.Conn(ctx)
		if err != nil {
			t.Fatalf("checkout conn %d: %v", i, err)
		}
		held = append(held, c)
	}
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()

	reqCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
	req := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/deployments/%d", dep.ID), nil).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	started := time.Now()
	router.ServeHTTP(rec, req)
	elapsed := time.Since(started)

	assertDatabaseBusyResponse(t, rec, 200)
	if elapsed > 2*time.Second {
		t.Fatalf("saturated pool write took %s, want fast fail near 250ms", elapsed)
	}
}

func assertDatabaseBusyResponse(t *testing.T, rec *httptest.ResponseRecorder, minWaitedMS float64) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After=%q, want 2", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q, want no-store", got)
	}
	var body struct {
		Code   string         `json:"code"`
		Error  string         `json:"error"`
		Params map[string]any `json:"params"`
		Retry  bool           `json:"retry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	if body.Code != messages.ErrorClusterDatabaseBusy || !body.Retry {
		t.Fatalf("body=%+v, want code=%s retry=true", body, messages.ErrorClusterDatabaseBusy)
	}
	waitedMS, _ := body.Params["waited_ms"].(float64)
	if waitedMS < minWaitedMS {
		t.Fatalf("waited_ms=%v, want >= %.0f", body.Params["waited_ms"], minWaitedMS)
	}
}

// GWKS-904: benchmark reads (GET /api/v1/benchmarks/{id}) and platform-token
// lists run on the dedicated read pool without queueing behind a held writer;
// POST /api/v1/benchmarks (managed target), POST /api/v1/platform-tokens, and
// DELETE /api/v1/platform-tokens/{id} fail fast at AdmissionWait with coded
// retryable 503 CLUSTER_DATABASE_BUSY rather than hanging or returning false
// 400/500 responses when the writer or read pool is saturated.
func TestNativeBenchmarkAndPlatformTokenRoutesRespectReadPoolAndAdmissionWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := store.OpenRuntimeWith(ctx, dbPath, bus.New(), store.OpenOptions{Backend: store.ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	signer, err := auth.NewTokenSigner("0123456789abcdef0123456789abcdef", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bearer, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "admin", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	var adminUser store.User
	if err := st.DB().Where("username = ?", "admin").First(&adminUser).Error; err != nil {
		t.Fatal(err)
	}
	_, tokRow, err := st.InTenant(store.DefaultTenantID).CreatePlatformToken(adminUser.ID, "gwks-904-del", store.PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode("gwks-904-node", store.HashToken("gwks-904-node-tok"), "gwks-904-host")
	if err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{
		Source: "huggingface", SourceID: "org/gwks-904", Revision: "main",
		Name: "gwks-904", WeightBytes: 1 << 30, Operations: `[{"type":"openai.chat"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	dep := &store.Deployment{
		TenantID: store.DefaultTenantID, Name: "gwks-904-dep", ServedName: "gwks-904-dep",
		ModelID: model.ID, NodeID: node.ID, Engine: "vllm", State: store.DeployActive,
	}
	if err := st.DB().Create(dep).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{
		TenantID: store.DefaultTenantID, UUID: "gwks-904-inst", DeploymentID: dep.ID,
		NodeID: node.ID, State: proto.InstRunning, APIPort: 31001,
	}); err != nil {
		t.Fatal(err)
	}
	run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		CreatedBy: adminUser.ID, Name: "existing-run", TargetKind: "instance",
		DeploymentID: dep.ID, InstanceUUID: "gwks-904-inst", Model: dep.ServedName,
		LoadOrigin: "server", Mode: "grid", State: "done",
	}, store.BenchmarkConflictRefuse)
	if err != nil {
		t.Fatal(err)
	}

	secretbox, err := auth.NewSecretbox("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	router := Router(Deps{
		Store:       st,
		AuthSigner:  signer,
		AISecretbox: secretbox,
		Server:      StaticServerSettings{Loopback: "http://127.0.0.1:8800"},
	})

	// 1. Hold the replicated writer admission slot.
	rawSQL, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	heldWriter, err := cluster.BeginWriterTransaction(ctx, rawSQL, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("GET benchmark bypasses held writer", func(t *testing.T) {
		reqCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d", run.ID), nil).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		started := time.Now()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET benchmark status=%d body=%s, want 200", rec.Code, rec.Body.String())
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("GET benchmark took %s while writer held; expected fast read", elapsed)
		}
	})

	createBenchBody := fmt.Sprintf(`{"name":"busy-create","target_kind":"instance","deployment_id":%d,"load_origin":"server","tokenizer_source":"estimate","mode":"grid","search":{"concurrency":2},"dataset":{"kind":"random","input_tokens":8,"output_tokens":4}}`, dep.ID)
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "POST benchmark managed target", method: http.MethodPost, path: "/api/v1/benchmarks", body: createBenchBody},
		{name: "POST platform token", method: http.MethodPost, path: "/api/v1/platform-tokens", body: `{"name":"busy-tok","scope":"read"}`},
		{name: "DELETE platform token", method: http.MethodDelete, path: fmt.Sprintf("/api/v1/platform-tokens/%d", tokRow.ID)},
	} {
		t.Run("held writer "+tc.name, func(t *testing.T) {
			reqCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(reqCtx)
			req.Header.Set("Authorization", "Bearer "+bearer)
			rec := httptest.NewRecorder()
			started := time.Now()
			router.ServeHTTP(rec, req)
			elapsed := time.Since(started)
			assertDatabaseBusyResponse(t, rec, 200)
			if elapsed > 2*time.Second {
				t.Fatalf("%s took %s, want fast fail near 250ms", tc.name, elapsed)
			}
		})
	}
	_ = heldWriter.Rollback()

	// 2. Saturate the read pool and verify benchmark reads & pre-work target
	//    resolution fail fast with 503 CLUSTER_DATABASE_BUSY instead of
	//    hanging or translating into 400 BENCHMARK_TARGET_INACTIVE.
	rawRead, err := st.ReadDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	maxRead := rawRead.Stats().MaxOpenConnections
	heldReads := make([]*sql.Conn, 0, maxRead)
	for i := 0; i < maxRead; i++ {
		c, err := rawRead.Conn(ctx)
		if err != nil {
			t.Fatalf("checkout read conn %d: %v", i, err)
		}
		heldReads = append(heldReads, c)
	}
	defer func() {
		for _, c := range heldReads {
			_ = c.Close()
		}
	}()

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "GET benchmark on saturated read pool", method: http.MethodGet, path: fmt.Sprintf("/api/v1/benchmarks/%d", run.ID)},
		{name: "POST benchmark target resolution on saturated read pool", method: http.MethodPost, path: "/api/v1/benchmarks", body: createBenchBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(reqCtx)
			req.Header.Set("Authorization", "Bearer "+bearer)
			rec := httptest.NewRecorder()
			started := time.Now()
			router.ServeHTTP(rec, req)
			elapsed := time.Since(started)
			assertDatabaseBusyResponse(t, rec, 200)
			if elapsed > 2*time.Second {
				t.Fatalf("%s took %s, want fast fail near 250ms", tc.name, elapsed)
			}
		})
	}
}

// GWKS-1026: MCP tools/list authenticated with an unprimed platform token must
// return 200 immediately without waiting on the replicated writer or a slow
// last_used_at commit; when the read pool is saturated, POST /api/v1/mcp and
// GET /api/v1/mcp/status fail fast at AdmissionWait with coded retryable 503
// CLUSTER_DATABASE_BUSY + Retry-After: 2 rather than hanging past W or
// returning 403 MCP_DISABLED / 500 CLUSTER_WRITE_OUTCOME_UNKNOWN.
func TestNativeMCPToolsListDecouplesLastUsedAndBoundsSettingCheck(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := store.OpenRuntimeWith(ctx, dbPath, bus.New(), store.OpenOptions{Backend: store.ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	signer, err := auth.NewTokenSigner("0123456789abcdef0123456789abcdef", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	var adminUser store.User
	if err := st.DB().Where("username = ?", "admin").First(&adminUser).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(store.SettingMCPEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	unprimedToken, _, err := st.InTenant(store.DefaultTenantID).CreatePlatformToken(adminUser.ID, "mcp-read", store.PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	router := Router(Deps{Store: st, AuthSigner: signer})

	// 1. Hold the replicated writer slot: POST /api/v1/mcp tools/list with an
	//    unprimed platform token (which triggers last_used_at) must still return
	//    200 immediately without queueing behind the writer.
	rawSQL, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	heldWriter, err := cluster.BeginWriterTransaction(ctx, rawSQL, nil)
	if err != nil {
		t.Fatal(err)
	}
	listBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(listBody)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+unprimedToken)
	rec := httptest.NewRecorder()
	started := time.Now()
	router.ServeHTTP(rec, req)
	elapsed := time.Since(started)
	_ = heldWriter.Rollback()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tools"`) {
		t.Fatalf("POST /api/v1/mcp tools/list while writer held: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("POST /api/v1/mcp tools/list took %s while writer held; want async last_used_at (<200ms)", elapsed)
	}

	// 2. Saturate the read pool: both POST /api/v1/mcp (with cached token so
	//    requireMCPEnabled hits the saturated read pool) and GET /api/v1/mcp/status
	//    must fail fast at AdmissionWait with retryable 503 CLUSTER_DATABASE_BUSY.
	rawRead, err := st.ReadDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	maxRead := rawRead.Stats().MaxOpenConnections
	heldReads := make([]*sql.Conn, 0, maxRead)
	for i := 0; i < maxRead; i++ {
		c, err := rawRead.Conn(ctx)
		if err != nil {
			t.Fatalf("checkout read conn %d: %v", i, err)
		}
		heldReads = append(heldReads, c)
	}
	defer func() {
		for _, c := range heldReads {
			_ = c.Close()
		}
	}()

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "POST /api/v1/mcp tools/list", method: http.MethodPost, path: "/api/v1/mcp", body: listBody},
		{name: "GET /api/v1/mcp/status", method: http.MethodGet, path: "/api/v1/mcp/status"},
	} {
		t.Run("saturated read pool "+tc.name, func(t *testing.T) {
			reqCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(reqCtx)
			req.Header.Set("Authorization", "Bearer "+unprimedToken)
			rec := httptest.NewRecorder()
			started := time.Now()
			router.ServeHTTP(rec, req)
			elapsed := time.Since(started)
			assertDatabaseBusyResponse(t, rec, 200)
			if elapsed > 2*time.Second {
				t.Fatalf("%s took %s, want fast fail near 250ms", tc.name, elapsed)
			}
		})
	}
}
