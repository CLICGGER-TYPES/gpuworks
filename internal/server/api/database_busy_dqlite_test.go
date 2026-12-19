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
	"testing"
	"time"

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
