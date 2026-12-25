package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	clusterid "gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type stubClusterMembership struct{}

func (stubClusterMembership) Members(context.Context) (dto.ClusterMembersResponse, error) {
	return dto.ClusterMembersResponse{ClusterID: strings.Repeat("a", 32), Members: []dto.ClusterMember{}}, nil
}

func (stubClusterMembership) Remove(context.Context, dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error) {
	return dto.ClusterMembershipChangeResponse{}, nil
}

func (stubClusterMembership) Replace(context.Context, dto.ClusterMemberReplaceRequest) (dto.ClusterMembershipChangeResponse, error) {
	return dto.ClusterMembershipChangeResponse{}, nil
}

func TestClusterManagementRoutesRespectClosureReasonsAndDBUnavailable(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	admin, err := st.InTenant(store.DefaultTenantID).UserByUsernameContext(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	rawCookie, _, err := st.CreateManagementSessionContext(ctx, admin, 15*time.Minute, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	clusterID := strings.Repeat("a", 32)
	now := time.Now().UTC()
	ca, caKey, err := clusterid.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := clusterid.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := clusterid.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InitializeClusterIdentity(ctx, store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("cluster-management-closure-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	var currentClosure *messages.Refusal
	router, err := ClusterEnrollmentRouter(ctx, ClusterEnrollmentDeps{
		Store:      st,
		Signer:     signer,
		Issuer:     authority,
		PublicURL:  "https://127.0.0.1:9910",
		Membership: stubClusterMembership{},
		Closure:    func() *messages.Refusal { return currentClosure },
	})
	if err != nil {
		t.Fatal(err)
	}

	routes := []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/v1/cluster/invitations", `{}`},
		{http.MethodGet, "/api/v1/cluster/members", ``},
		{http.MethodPost, "/api/v1/cluster/members/remove", `{"key_fingerprint":"` + strings.Repeat("b", 64) + `"}`},
		{http.MethodPost, "/api/v1/cluster/members/replace", `{"key_fingerprint":"` + strings.Repeat("b", 64) + `","replacement_key_fingerprint":"` + strings.Repeat("c", 64) + `"}`},
		{http.MethodPost, "/api/v1/cluster/enrollment/certificate", `{}`},
		{http.MethodPost, "/api/v1/cluster/enrollment/certificate/recover", `{}`},
	}

	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.TLS = &tls.ConnectionState{HandshakeComplete: true}
		req.AddCookie(&http.Cookie{Name: managementCookie, Value: rawCookie})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	closures := []struct {
		name           string
		refusal        *messages.Refusal
		wantCode       string
		wantRetryAfter bool
	}{
		{
			name:           "superseded",
			refusal:        messages.Persistent(messages.ErrorClusterDataSuperseded, map[string]any{"generation": "1", "superseding_generation": "2", "peer": "peer-a"}, "superseded"),
			wantCode:       messages.ErrorClusterDataSuperseded,
			wantRetryAfter: false,
		},
		{
			name:           "clock_skew",
			refusal:        messages.Retryable(ErrorClusterClockSkew, 5*time.Second, map[string]any{"offset_ms": int64(45000), "limit_ms": int64(30000)}, "clock skew"),
			wantCode:       ErrorClusterClockSkew,
			wantRetryAfter: true,
		},
		{
			name:           "member_revoked",
			refusal:        messages.Retryable(ErrorClusterUnavailable, 5*time.Second, map[string]any{"reason": "member_revoked"}, "unavailable"),
			wantCode:       ErrorClusterUnavailable,
			wantRetryAfter: true,
		},
	}

	for _, tc := range closures {
		currentClosure = tc.refusal
		for _, rt := range routes {
			rec := send(rt.method, rt.path, rt.body)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s %s %s: status=%d want 503 body=%s", tc.name, rt.method, rt.path, rec.Code, rec.Body.String())
			}
			var got struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Code != tc.wantCode {
				t.Fatalf("%s %s %s: code=%q want %q body=%s", tc.name, rt.method, rt.path, got.Code, tc.wantCode, rec.Body.String())
			}
			hasRetry := rec.Header().Get("Retry-After") != ""
			if hasRetry != tc.wantRetryAfter {
				t.Fatalf("%s %s %s: Retry-After present=%v want %v", tc.name, rt.method, rt.path, hasRetry, tc.wantRetryAfter)
			}
		}
	}

	// Clearing closure restores all management routes.
	currentClosure = nil
	if rec := send(http.MethodGet, "/api/v1/cluster/members", ""); rec.Code != http.StatusOK {
		t.Fatalf("open management GET members: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(http.MethodPost, "/api/v1/cluster/invitations", `{}`); rec.Code != http.StatusCreated {
		t.Fatalf("open management POST invitations: %d %s", rec.Code, rec.Body.String())
	}

	// Database unavailable during session verification returns 503
	// CLUSTER_UNAVAILABLE with Retry-After, never 401 or 404 (ADR 0109 D19).
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, rt := range routes[:4] {
		rec := send(rt.method, rt.path, rt.body)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("db unavailable %s %s: status=%d want 503 body=%s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Fatalf("db unavailable %s %s: missing Retry-After", rt.method, rt.path)
		}
		var got struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Code != ErrorClusterUnavailable {
			t.Fatalf("db unavailable %s %s: code=%q want %s body=%s", rt.method, rt.path, got.Code, ErrorClusterUnavailable, rec.Body.String())
		}
	}
}
