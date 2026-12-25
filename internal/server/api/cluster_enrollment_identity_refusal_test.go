package api

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	clusteridentity "gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A member whose stored cluster identity is no longer the one its
// enrollment listener was built for refuses an invitation, a certificate
// request and a certificate recovery before it does anything: the identity
// is only read (clusterEnrollment.current), so the refusal stands, 503
// CLUSTER_UNAVAILABLE, with the handler's ledger opened and nothing sent in
// it (ADR 0147 decision 2).
//
// go test ./internal/server/api -run TestEnrollmentIdentityRefusalComesBeforeWork
func TestEnrollmentIdentityRefusalComesBeforeWork(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, t.Name()), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now()
	clusterID := strings.Repeat("c", 32)
	ca, caKey, err := clusteridentity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := clusteridentity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := clusteridentity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InitializeClusterIdentity(t.Context(), store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("cluster-enrollment-identity-refusal-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "enrollment-admin", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	h, err := ClusterEnrollmentRouter(t.Context(), ClusterEnrollmentDeps{Store: st, Signer: signer, Issuer: authority, PublicURL: "https://127.0.0.1:9910"})
	if err != nil {
		t.Fatal(err)
	}
	// The stored identity moves on after the listener was built.
	if err := st.DB().Model(&store.ClusterIdentity{}).Where("id = ?", 1).UpdateColumn("protocol", store.ClusterProtocolVersion+1).Error; err != nil {
		t.Fatal(err)
	}

	want := `{"code":"CLUSTER_UNAVAILABLE","error":"cluster enrollment identity is unavailable","retry":false}` + "\n"
	for _, route := range []string{
		"POST /api/v1/cluster/invitations",
		"POST /api/v1/cluster/enrollment/certificate",
		"POST /api/v1/cluster/enrollment/certificate/recover",
	} {
		t.Run(route, func(t *testing.T) {
			watch := watchLedgers(t)
			_, path, _ := strings.Cut(route, " ")
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			req.TLS = &tls.ConnectionState{HandshakeComplete: true}
			req.Header.Set("Authorization", "Bearer "+session)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != want {
				t.Fatalf("%d %s, want 503 %s", rec.Code, rec.Body, want)
			}
			expectRefusalBeforeWork(t, watch, route, ErrorClusterUnavailable)
		})
	}
}
