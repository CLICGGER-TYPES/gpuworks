//go:build linux && dqlite

package app

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type bootstrapPolicyFixture struct {
	clusterID string
	caPin     string
	caPEM     []byte
	authority *identity.Authority
	trust     *identity.Trust
}

func newBootstrapPolicyFixture(t *testing.T) *bootstrapPolicyFixture {
	t.Helper()
	now := time.Now().UTC()
	clusterID := strings.Repeat("a", 32)
	caPEM, caKeyPEM, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	caPin, err := identity.CertificateFingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.LoadAuthority(caPEM, caKeyPEM, clusterID, caPin, now)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(caPEM, clusterID, caPin, now)
	if err != nil {
		t.Fatal(err)
	}
	return &bootstrapPolicyFixture{
		clusterID: clusterID,
		caPin:     caPin,
		caPEM:     caPEM,
		authority: authority,
		trust:     trust,
	}
}

func (f *bootstrapPolicyFixture) issueMember(t *testing.T, addr string) (certPEM, keyPEM []byte, fp string) {
	t.Helper()
	now := time.Now().UTC()
	keyPEM, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := identity.NewMemberCSR(keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	fp, err = identity.CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err = f.authority.IssueMember(csr, fp, addr, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, keyPEM, fp
}

func writeMemberEnrollmentDir(t *testing.T, dataDir string, info EnrollmentInfo, certPEM, keyPEM []byte) {
	t.Helper()
	dir := filepath.Join(dataDir, enrollmentDirectory)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.pem"), certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.key"), keyPEM, 0600); err != nil {
		t.Fatal(err)
	}
}

type runtimePolicyAdapter struct {
	rt *identity.RuntimeTransportPolicy
}

func (a runtimePolicyAdapter) TransportPolicySnapshot() (identity.TransportPolicy, error) {
	return a.rt.Snapshot()
}

func (a runtimePolicyAdapter) ApplyTransportPolicySnapshot(snap identity.TransportPolicy) (identity.TransportPolicy, error) {
	return a.rt.Apply(snap)
}

func TestTransportPolicyEndpointAuthAndSupersededResponder(t *testing.T) {
	fx := newBootstrapPolicyFixture(t)
	serverCert, serverKey, serverFP := fx.issueMember(t, "127.0.0.1:9920")
	activeCert, activeKey, activeFP := fx.issueMember(t, "127.0.0.1:9921")
	revokedCert, revokedKey, revokedFP := fx.issueMember(t, "127.0.0.1:9922")

	// Non-cluster CA certificate.
	otherCA, otherCAKey, err := identity.NewAuthority(strings.Repeat("f", 32), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	otherPin, err := identity.CertificateFingerprint(otherCA)
	if err != nil {
		t.Fatal(err)
	}
	otherAuth, err := identity.LoadAuthority(otherCA, otherCAKey, strings.Repeat("f", 32), otherPin, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	nonCAKey, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	nonCACSR, err := identity.NewMemberCSR(nonCAKey)
	if err != nil {
		t.Fatal(err)
	}
	nonCAFP, err := identity.CSRKeyFingerprint(nonCACSR)
	if err != nil {
		t.Fatal(err)
	}
	nonCACert, err := otherAuth.IssueMember(nonCACSR, nonCAFP, "127.0.0.1:9923", time.Now().UTC(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "policy-auth.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	id := store.ClusterIdentity{ClusterID: fx.clusterID, CAFingerprint: fx.caPin, Protocol: proto.ClusterProtocolVersion}
	if _, err := st.InitializeClusterIdentity(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InitializeClusterSeedAdmission(t.Context(), fx.clusterID, serverFP, "127.0.0.1:9920"); err != nil {
		t.Fatal(err)
	}
	admin := store.User{TenantID: store.DefaultTenantID, Username: "admin", Role: "admin"}
	if err := st.DB().Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		fp   string
		addr string
	}{
		{activeFP, "127.0.0.1:9921"},
		{revokedFP, "127.0.0.1:9922"},
	} {
		_, tok, err := st.IssueClusterInvitation(t.Context(), fx.clusterID, admin.ID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ClaimClusterInvitation(t.Context(), fx.clusterID, tok, m.fp, m.addr); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.RevokeClusterAdmission(t.Context(), fx.clusterID, revokedFP); err != nil {
		t.Fatal(err)
	}

	serverPair, err := tls.X509KeyPair(append(slices.Clone(serverCert), fx.caPEM...), serverKey)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{serverPair}}, fx.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	bundle := &enrollmentBundle{
		info:  EnrollmentInfo{ClusterID: fx.clusterID, CAFingerprint: fx.caPin, Protocol: proto.ClusterProtocolVersion},
		trust: fx.trust,
	}
	var superseded atomic.Bool
	router := chi.NewRouter()
	registerEnrollmentTransportPolicyWithGuard(router, bundle, st, superseded.Load)
	srv := httptest.NewUnstartedServer(router)
	srv.TLS = tlsCfg
	srv.StartTLS()
	defer srv.Close()

	client, err := enrollment.NewClient(srv.URL+enrollmentCertificatePath, fx.clusterID, fx.caPin, proto.ClusterProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// 1. Valid active peer succeeds and sees active + revoked keys.
	snap, err := client.FetchTransportPolicy(t.Context(), activeCert, activeKey)
	if err != nil {
		t.Fatalf("active peer fetch failed: %v", err)
	}
	if !slices.Contains(snap.AllowedKeys, activeFP) || !slices.Contains(snap.AllowedKeys, serverFP) || !slices.Contains(snap.RevokedKeys, revokedFP) {
		t.Fatalf("unexpected snapshot keys: %+v", snap)
	}

	// 2. Removed/revoked peer is rejected with 403 Forbidden.
	_, err = client.FetchTransportPolicy(t.Context(), revokedCert, revokedKey)
	var statusErr *enrollment.StatusError
	if err == nil || !errorsAsStatus(err, &statusErr) || statusErr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for revoked peer, got %v", err)
	}

	// 3. Non-CA cert is rejected (TLS handshake or 401/403).
	if _, err := client.FetchTransportPolicy(t.Context(), nonCACert, nonCAKey); err == nil {
		t.Fatal("expected non-CA client cert to be rejected")
	}

	// 4. Superseded responder returns 503 Service Unavailable.
	superseded.Store(true)
	_, err = client.FetchTransportPolicy(t.Context(), activeCert, activeKey)
	statusErr = nil
	if err == nil || !errorsAsStatus(err, &statusErr) || statusErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when responder is superseded, got %v", err)
	}
}

func errorsAsStatus(err error, target **enrollment.StatusError) bool {
	if err == nil {
		return false
	}
	for err != nil {
		if s, ok := err.(*enrollment.StatusError); ok {
			*target = s
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestBootstrapTransportPolicyRefreshesStaleRuntimePolicyAndPersistsOrigins(t *testing.T) {
	fx := newBootstrapPolicyFixture(t)
	certA, keyA, fpA := fx.issueMember(t, "127.0.0.1:9930")
	certB, keyB, fpB := fx.issueMember(t, "127.0.0.1:9931")
	_, _, fpC := fx.issueMember(t, "127.0.0.1:9932")
	_, _, fpD := fx.issueMember(t, "127.0.0.1:9933")

	// Start peer A's authoritative /_cluster/transport-policy server with {A, B, D} allowed and {C} revoked.
	stA, err := store.Open(filepath.Join(t.TempDir(), "peer-a.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stA.Close() })
	id := store.ClusterIdentity{ClusterID: fx.clusterID, CAFingerprint: fx.caPin, Protocol: proto.ClusterProtocolVersion}
	if _, err := stA.InitializeClusterIdentity(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := stA.InitializeClusterSeedAdmission(t.Context(), fx.clusterID, fpA, "127.0.0.1:9930"); err != nil {
		t.Fatal(err)
	}
	admin := store.User{TenantID: store.DefaultTenantID, Username: "admin", Role: "admin"}
	if err := stA.DB().Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ fp, addr string }{{fpB, "127.0.0.1:9931"}, {fpC, "127.0.0.1:9932"}, {fpD, "127.0.0.1:9933"}} {
		_, tok, err := stA.IssueClusterInvitation(t.Context(), fx.clusterID, admin.ID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stA.ClaimClusterInvitation(t.Context(), fx.clusterID, tok, m.fp, m.addr); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stA.RevokeClusterAdmission(t.Context(), fx.clusterID, fpC); err != nil {
		t.Fatal(err)
	}

	pairA, err := tls.X509KeyPair(append(slices.Clone(certA), fx.caPEM...), keyA)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfgA, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pairA}}, fx.caPEM)
	if err != nil {
		t.Fatal(err)
	}
	bundleA := &enrollmentBundle{
		info:  EnrollmentInfo{ClusterID: fx.clusterID, CAFingerprint: fx.caPin, Protocol: proto.ClusterProtocolVersion},
		trust: fx.trust,
	}
	routerA := chi.NewRouter()
	registerEnrollmentTransportPolicy(routerA, bundleA, stA)
	srvA := httptest.NewUnstartedServer(routerA)
	srvA.TLS = tlsCfgA
	srvA.StartTLS()
	defer srvA.Close()

	// Prepare member B with stale legacy transport-policy.json ({A, B, C}, SourceRevision=2) and persisted peer origins.
	dataDirB := t.TempDir()
	writeMemberEnrollmentDir(t, dataDirB, EnrollmentInfo{
		ClusterID:     fx.clusterID,
		CAFingerprint: fx.caPin,
		Protocol:      proto.ClusterProtocolVersion,
		PublicURL:     "https://127.0.0.1:9999",
		ListenAddress: "127.0.0.1:9999",
	}, certB, keyB)

	// Persist peer origins via newPeerOriginsPersister (includes A and dead C, excludes revoked entries).
	persister := newPeerOriginsPersister(dataDirB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	revokedTime := time.Now().UTC()
	persister(id, []store.ClusterAdmission{
		{KeyFingerprint: fpA, EnrollmentOrigin: srvA.URL},
		{KeyFingerprint: fpB, EnrollmentOrigin: "https://127.0.0.1:9999"},
		{KeyFingerprint: fpC, EnrollmentOrigin: "https://127.0.0.1:1"}, // unreachable dead peer
		{KeyFingerprint: strings.Repeat("9", 64), EnrollmentOrigin: "https://127.0.0.1:9998", RevokedAt: &revokedTime},
	})
	loadedOrigins, ok, err := enrollment.LoadPeerOrigins(clusterPeerOriginsPath(dataDirB))
	if err != nil || !ok || len(loadedOrigins.Peers) != 3 {
		t.Fatalf("expected 3 active persisted peer origins (excluding revoked), got ok=%v err=%v peers=%+v", ok, err, loadedOrigins.Peers)
	}

	// Publish legacy transport-policy.json (no peer origins inside it) containing only {A, B, C}.
	policyDir := filepath.Join(dataDirB, "gpuworks.db.join")
	if err := os.MkdirAll(policyDir, 0700); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(policyDir, "transport-policy.json")
	staleAllowed := []string{fpA, fpB, fpC}
	slices.Sort(staleAllowed)
	if err := identity.PublishTransportPolicy(policyPath, 0, identity.TransportPolicy{
		ClusterID:      fx.clusterID,
		CAFingerprint:  fx.caPin,
		Revision:       1,
		SourceRevision: 2,
		AllowedKeys:    staleAllowed,
		RevokedKeys:    []string{},
	}); err != nil {
		t.Fatal(err)
	}
	rtPolicy, err := identity.OpenRuntimeTransportPolicy(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtPolicy.Close() }()
	if _, _, err := rtPolicy.TLSConfigs(fx.trust, certB, keyB, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	// Before bootstrap refresh, D is rejected and C is still allowed.
	if err := rtPolicy.Authorize(fpD); err == nil {
		t.Fatal("expected D to be rejected before bootstrap refresh")
	}
	if err := rtPolicy.Authorize(fpC); err != nil {
		t.Fatalf("expected C to be allowed before bootstrap refresh: %v", err)
	}

	cfgB := Config{DataDir: dataDirB, DBPath: filepath.Join(dataDirB, "gpuworks.db")}
	if err := bootstrapTransportPolicyOnce(t.Context(), cfgB, runtimePolicyAdapter{rt: rtPolicy}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil); err != nil {
		t.Fatalf("bootstrapTransportPolicyOnce failed: %v", err)
	}

	// After bootstrap refresh: D is authorized, C is rejected, and on-disk transport-policy.json is updated atomically.
	if err := rtPolicy.Authorize(fpD); err != nil {
		t.Fatalf("expected D to be authorized after bootstrap refresh: %v", err)
	}
	if err := rtPolicy.Authorize(fpC); err == nil {
		t.Fatal("expected C to be rejected after bootstrap refresh")
	}
	onDisk, err := identity.LoadTransportPolicy(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(onDisk.AllowedKeys, fpD) || !slices.Contains(onDisk.RevokedKeys, fpC) || onDisk.Revision != 2 {
		t.Fatalf("unexpected on-disk policy after bootstrap refresh: %+v", onDisk)
	}
}

func TestCollectBootstrapPeerOriginsFallsBackWhenOriginsFileAbsent(t *testing.T) {
	fx := newBootstrapPolicyFixture(t)
	certB, keyB, fpB := fx.issueMember(t, "127.0.0.1:9941")
	dataDir := t.TempDir()
	writeMemberEnrollmentDir(t, dataDir, EnrollmentInfo{
		ClusterID:     fx.clusterID,
		CAFingerprint: fx.caPin,
		Protocol:      proto.ClusterProtocolVersion,
		PublicURL:     "https://10.0.0.2:9443",
		ListenAddress: "10.0.0.2:9443",
	}, certB, keyB)
	raftDir := filepath.Join(dataDir, "gpuworks.db.dqlite")
	if err := os.MkdirAll(raftDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(raftDir, "info.yaml"), []byte("ID: 2\nAddress: 10.0.0.2:9001\nRole: 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(raftDir, "cluster.yaml"), []byte("- ID: 1\n  Address: 10.0.0.1:9001\n  Role: 0\n- ID: 2\n  Address: 10.0.0.2:9001\n  Role: 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	joinDir := filepath.Join(dataDir, "gpuworks.db.join")
	if err := os.MkdirAll(joinDir, 0700); err != nil {
		t.Fatal(err)
	}
	joinCfg, _ := json.Marshal(ClusterJoinInfo{
		ClusterJoinTarget: ClusterJoinTarget{
			ClusterID:        fx.clusterID,
			CAFingerprint:    fx.caPin,
			Protocol:         proto.ClusterProtocolVersion,
			EnrollmentURL:    "https://10.0.0.10:9443" + enrollmentCertificatePath,
			EnrollmentOrigin: "https://10.0.0.2:9443",
			EnrollmentListen: "10.0.0.2:9443",
			Address:          "10.0.0.2:9001",
		},
		KeyFingerprint: fpB,
	})
	if err := os.WriteFile(filepath.Join(joinDir, "config.json"), joinCfg, 0600); err != nil {
		t.Fatal(err)
	}

	cfg := Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "gpuworks.db")}
	creds, err := readClosedMemberCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	origins := collectBootstrapPeerOrigins(cfg, creds, "https://10.0.0.2:9443", slog.New(slog.NewTextHandler(io.Discard, nil)))
	want := []string{"https://10.0.0.10:9443", "https://10.0.0.1:9443"}
	if !slices.Equal(origins, want) {
		t.Fatalf("fallback origins = %v, want %v", origins, want)
	}
}
