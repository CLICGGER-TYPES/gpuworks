//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/requestdrain"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// TestMemberStorageFullRefusesOnlyBusinessWriteDirectAndForwarded verifies
// ADR 0109 decisions 3, 4, 5 & 7 end-to-end across a real two-member mTLS
// forwarding chain: when the leader is critical with no ok voter to hand off
// to, ONLY business_write requests get HTTP 507 SERVER_STORAGE_FULL (with
// X-Gpuworks-Refusal: storage_full), both directly on the leader and forwarded
// from the follower. Inference, auth, agent_enroll, reads, readyz and healthz
// continue normally.
func TestMemberStorageFullRefusesOnlyBusinessWriteDirectAndForwarded(t *testing.T) {
	const MiB = int64(1 << 20)
	crit := cluster.StorageHeadroom{
		AvailableBytes: 40 * MiB,
		TotalBytes:     500 * MiB,
		RequiredBytes:  144 * MiB,
		CriticalBytes:  72 * MiB,
		Level:          cluster.HeadroomCritical,
		SampledAt:      time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC),
	}
	okPeer := cluster.StorageHeadroom{
		AvailableBytes: 350 * MiB,
		TotalBytes:     500 * MiB,
		RequiredBytes:  144 * MiB,
		CriticalBytes:  72 * MiB,
		Level:          cluster.HeadroomOK,
		SampledAt:      time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC),
	}

	dataDir := t.TempDir()
	hr1 := newMemberStorageHeadroom(dataDir, "")
	hr1.setForTest(1, crit, true)
	hr2 := newMemberStorageHeadroom(t.TempDir(), "")
	hr2.setForTest(2, okPeer, false)

	c := newForwardClusterWith(t, func(m *forwardMember) {
		m.forward.local = m.forward.withStorageFull(m.forward.local)
		switch m.id {
		case 1:
			m.forward.headroom = hr1
			m.forward.answers = func(name string) MemberAnswerer {
				if name != memberAskStorageHeadroom {
					return nil
				}
				return func(context.Context, []byte) ([]byte, error) { return json.Marshal(hr1.current()) }
			}
		case 2:
			m.forward.headroom = hr2
			m.forward.answers = func(name string) MemberAnswerer {
				if name != memberAskStorageHeadroom {
					return nil
				}
				return func(context.Context, []byte) ([]byte, error) { return json.Marshal(hr2.current()) }
			}
		}
	}, 1, 2)
	c.lead(1)

	// Member question over the mTLS member route returns the peer's headroom.
	gotPeer, err := c.members[1].forward.askStorageHeadroom(t.Context(), 2)
	if err != nil || gotPeer.Level != cluster.HeadroomOK || gotPeer.AvailableBytes != okPeer.AvailableBytes {
		t.Fatalf("askStorageHeadroom(2) = %+v, %v", gotPeer, err)
	}
	// Public listener refuses /_member/ask/storage_headroom with 404 (Decision 5).
	pubAsk := doPublic(t, c.members[1].public.URL, http.MethodPost, memberAskPrefix+memberAskStorageHeadroom)
	if pubAsk.StatusCode != http.StatusNotFound {
		t.Fatalf("public /_member/ask/storage_headroom = %d, want 404", pubAsk.StatusCode)
	}
	_ = pubAsk.Body.Close()

	// Check both direct (member 1 = leader) and forwarded (member 2 = follower -> leader 1).
	for _, memberID := range []uint64{1, 2} {
		// business_write -> 507 SERVER_STORAGE_FULL + X-Gpuworks-Refusal: storage_full.
		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/api/v1/nodes"},
			{http.MethodPut, "/api/v1/settings/gateway_timeout_seconds"},
			{http.MethodPost, "/api/v1/batches"},
			{http.MethodPost, "/api/v1/benchmarks"},
			{http.MethodDelete, "/api/v1/deployments/1"},
		} {
			resp := doPublic(t, c.members[memberID].public.URL, tc.method, tc.path)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusInsufficientStorage {
				t.Fatalf("member %d %s %s: status=%d body=%s, want 507", memberID, tc.method, tc.path, resp.StatusCode, body)
			}
			if got := resp.Header.Get(businessRefusalHeader); got != refusalStorageFull {
				t.Fatalf("member %d %s %s: refusal=%q, want %q", memberID, tc.method, tc.path, got, refusalStorageFull)
			}
			var decoded struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(body, &decoded); err != nil || decoded.Code != api.ErrorServerStorageFull {
				t.Fatalf("member %d %s %s: body=%s err=%v", memberID, tc.method, tc.path, body, err)
			}
			if decoded.Params["path"] != dataDir {
				t.Fatalf("member %d %s %s: params=%v, want path=%q", memberID, tc.method, tc.path, decoded.Params, dataDir)
			}
		}

		// inference, auth, agent_enroll, reads, readyz, healthz continue normally (NOT 507).
		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/v1/chat/completions"},
			{http.MethodPost, "/v1/embeddings"},
			{http.MethodPost, "/api/v1/auth/login"},
			{http.MethodPost, "/api/v1/auth/logout"},
			{http.MethodPost, "/api/v1/kube/enroll"},
			{http.MethodPost, "/api/v1/slurm/enroll"},
			{http.MethodPost, "/api/v1/slurm/gpu-nodes"},
			{http.MethodGet, "/api/v1/nodes"},
			{http.MethodGet, "/api/v1/readyz"},
			{http.MethodGet, "/healthz"},
			{http.MethodGet, "/api/v1/healthz"},
		} {
			resp := doPublic(t, c.members[memberID].public.URL, tc.method, tc.path)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("member %d %s %s: status=%d body=%s, want 200 (must not be blocked by storage_full)", memberID, tc.method, tc.path, resp.StatusCode, body)
			}
		}
	}

	// Verify healthz DTO summary and member_storage_headroom check.
	ans := hr1.healthAnswer(1)
	if ans == nil || ans.Level != "critical" || ans.Check == nil ||
		ans.Check.ID != cluster.CheckIDMemberStorageHeadroom ||
		ans.Check.Status != proto.CheckFail ||
		ans.Check.Message.Code != messages.ErrorMemberStorageCritical {
		t.Fatalf("healthAnswer(1) = %+v", ans)
	}
}

func TestStorageHeadroomBannersShownToAdministratorsOnly(t *testing.T) {
	const MiB = int64(1 << 20)
	hr := newMemberStorageHeadroom(t.TempDir(), "")
	hr.setForTest(1, cluster.StorageHeadroom{
		AvailableBytes: 300 * MiB, TotalBytes: 500 * MiB, RequiredBytes: 144 * MiB, CriticalBytes: 72 * MiB,
		Level: cluster.HeadroomOK, SampledAt: time.Now().UTC(),
	}, false)
	hr.setPeerForTest(2, cluster.StorageHeadroom{
		AvailableBytes: 100 * MiB, TotalBytes: 500 * MiB, RequiredBytes: 144 * MiB, CriticalBytes: 72 * MiB,
		Level: cluster.HeadroomLow, SampledAt: time.Now().UTC(),
	})
	hr.setPeerForTest(3, cluster.StorageHeadroom{
		AvailableBytes: 40 * MiB, TotalBytes: 500 * MiB, RequiredBytes: 144 * MiB, CriticalBytes: 72 * MiB,
		Level: cluster.HeadroomCritical, SampledAt: time.Now().UTC(),
	})

	source := &storageHeadroomBanners{headroom: hr}
	// Platform admin sees banners for member 2 (warning/low) and member 3 (danger/critical), not member 1 (ok).
	adminClaims := auth.Claims{Username: "admin", Role: auth.RoleAdmin, TenantID: 1}
	banners := source.Banners(t.Context(), adminClaims)
	if len(banners) != 2 {
		t.Fatalf("admin banners = %+v, want 2", banners)
	}
	if banners[0].ID != "member_storage_headroom_2" || banners[0].Severity != "warning" || banners[0].Message.Code != messages.ErrorMemberStorageLow {
		t.Fatalf("banner[0] = %+v", banners[0])
	}
	if banners[1].ID != "member_storage_headroom_3" || banners[1].Severity != "danger" || banners[1].Message.Code != messages.ErrorMemberStorageCritical {
		t.Fatalf("banner[1] = %+v", banners[1])
	}

	// Non-admin and tenant-only admin users receive no banners.
	for _, claims := range []auth.Claims{
		{Username: "alice", Role: "member", TenantID: 1},
		{Username: "tadmin", Role: auth.RoleAdmin, TenantID: 2},
	} {
		if got := source.Banners(t.Context(), claims); len(got) != 0 {
			t.Fatalf("non-platform-admin banners (%+v) = %+v, want empty", claims, got)
		}
	}
}

func doPublic(t *testing.T, baseURL, method, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestClusterStorageHeadroomStatusReportAndObservation(t *testing.T) {
	const MiB = int64(1 << 20)
	sampled := time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)
	s := clusterStatus{
		id: 1, address: "10.0.0.1:9001",
		headroom: statusHeadroom{headroom: &enrollment.ClusterStorageHeadroom{
			Level: "low", AvailableBytes: 100 * MiB, TotalBytes: 500 * MiB, RequiredBytes: 144 * MiB, CriticalBytes: 72 * MiB, SampledAt: sampled,
		}},
		peers: []statusPeer{
			{
				id: 2, address: "10.0.0.2:9001",
				headroom: statusHeadroom{headroom: &enrollment.ClusterStorageHeadroom{
					Level: "critical", AvailableBytes: 40 * MiB, TotalBytes: 500 * MiB, RequiredBytes: 144 * MiB, CriticalBytes: 72 * MiB, SampledAt: sampled,
				}},
			},
			{
				id: 3, address: "10.0.0.3:9001",
				headroom: statusHeadroom{unknown: "no answer"},
			},
		},
	}
	var b strings.Builder
	s.formatStorageHeadroom(&b)
	report := b.String()
	for _, want := range []string{
		"Storage headroom:",
		"1 10.0.0.1:9001: low",
		"check=member_storage_headroom:warn",
		"2 10.0.0.2:9001: critical",
		"check=member_storage_headroom:fail",
		"3 10.0.0.3:9001: unknown (no answer)",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("report missing %q:\n%s", want, report)
		}
	}
	obs1 := headroomOf(1, s.headroom)
	if obs1 == nil || obs1.CheckID != cluster.CheckIDMemberStorageHeadroom || obs1.CheckStatus != proto.CheckWarn || obs1.CheckCode != messages.ErrorMemberStorageLow {
		t.Fatalf("headroomOf(1) = %+v", obs1)
	}
	obs2 := headroomOf(2, s.peers[0].headroom)
	if obs2 == nil || obs2.CheckStatus != proto.CheckFail || obs2.CheckCode != messages.ErrorMemberStorageCritical {
		t.Fatalf("headroomOf(2) = %+v", obs2)
	}
	if obs3 := headroomOf(3, s.peers[1].headroom); obs3 != nil {
		t.Fatalf("headroomOf(3) = %+v, want nil", obs3)
	}
}

// TestClusterModeSQLiteIOERRIsNotClassifiedAs507 verifies ADR 0109 decision 7:
// in cluster mode SERVER_STORAGE_FULL comes only from serving state, never
// inferred from dqlite's SQLITE_IOERR ("leader exec failed").
func TestClusterModeSQLiteIOERRIsNotClassifiedAs507(t *testing.T) {
	ioErr := errors.New("leader exec failed (SQLITE_IOERR)")
	if store.IsStorageFull(ioErr) {
		t.Fatal("IsStorageFull must not classify dqlite SQLITE_IOERR as storage full")
	}
	rec := httptest.NewRecorder()
	api.WriteError(rec, http.StatusInternalServerError, ioErr)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), api.ErrorServerStorageFull) {
		t.Fatalf("WriteError(SQLITE_IOERR) = %d %s, want 500 without SERVER_STORAGE_FULL", rec.Code, rec.Body.String())
	}
}

// Compile-time check that dto.MemberAnswers exposes StorageHeadroom.
var _ = dto.MemberAnswers{StorageHeadroom: &dto.MemberStorageHeadroom{}}

// TestForwardedStorageFullRespectsProofGraceAndDrainPrecedence verifies ADR
// 0109 decision 3 precedence on the forwarded path: drain refusal (503) and
// proof-expiry grace refusal (503 proof_expired) take precedence over 507
// SERVER_STORAGE_FULL.
func TestForwardedStorageFullRespectsProofGraceAndDrainPrecedence(t *testing.T) {
	const MiB = int64(1 << 20)
	crit := cluster.StorageHeadroom{
		AvailableBytes: 40 * MiB,
		TotalBytes:     500 * MiB,
		RequiredBytes:  144 * MiB,
		CriticalBytes:  72 * MiB,
		Level:          cluster.HeadroomCritical,
		SampledAt:      time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC),
	}
	hr1 := newMemberStorageHeadroom(t.TempDir(), "")
	hr1.setForTest(1, crit, true)

	grace := &proofGrace{}
	graceApp := &App{ha: &memberRuntime{grace: grace}}
	var drain *requestdrain.Set

	c := newForwardClusterWith(t, func(m *forwardMember) {
		if m.id != 1 {
			return
		}
		m.forward.headroom = hr1
		drain = newGenerationRequests(m.forward.refusals)
		m.forward.admitted = func() *requestdrain.Set { return drain }
		// Compose the same production order as member_runtime_dqlite.go:
		// requestdrain -> memberServiceHandler -> withStorageFull -> business.
		m.forward.local = memberServiceHandler(m.forward.withStorageFull(m.forward.local), graceApp, m.forward.refusals)
	}, 1, 2)
	c.lead(1)

	// 1. Leader in proof-expiry grace window: forwarded business_write gets
	// 503 proof_expired, NOT 507 storage_full.
	grace.mu.Lock()
	grace.active = true
	grace.mu.Unlock()
	resp := doPublic(t, c.members[2].public.URL, http.MethodPost, "/api/v1/nodes")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(businessRefusalHeader) != refusalProofExpired {
		t.Fatalf("during proof grace: status=%d refusal=%q, want 503 %q", resp.StatusCode, resp.Header.Get(businessRefusalHeader), refusalProofExpired)
	}
	grace.mu.Lock()
	grace.active = false
	grace.mu.Unlock()

	// 2. Leader draining (generation stopping): forwarded business_write gets
	// 503 generation_changed, NOT 507 storage_full.
	drain.Drain(time.Second)
	resp = doPublic(t, c.members[2].public.URL, http.MethodPost, "/api/v1/nodes")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(businessRefusalHeader) != refusalGenerationChanged {
		t.Fatalf("during drain: status=%d refusal=%q, want 503 %q", resp.StatusCode, resp.Header.Get(businessRefusalHeader), refusalGenerationChanged)
	}
}

// TestClusterStorageHeadroomHandlerAuthLiveAndFallback verifies that
// /_cluster/storage-headroom stays routed on the enrollment listener gate,
// enforces mTLS member authentication, serves live headroom when available,
// and falls back to filesystem sampling when live is nil.
func TestClusterStorageHeadroomHandlerAuthLiveAndFallback(t *testing.T) {
	if !listenerObservationPath(enrollment.ClusterStorageHeadroomPath) {
		t.Fatalf("listenerObservationPath(%q) = false, want true", enrollment.ClusterStorageHeadroomPath)
	}

	f := newClosedFactsTLSFixture(t)
	_, dataDir := diagnosticsMember(t, f, time.Now().UTC(), f.otherKey)
	requests := newMaterialRequestTracker()

	sampled := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	liveVal := &enrollment.ClusterStorageHeadroom{
		Level:          "low",
		AvailableBytes: 100 << 20,
		TotalBytes:     500 << 20,
		RequiredBytes:  144 << 20,
		CriticalBytes:  72 << 20,
		SampledAt:      sampled,
	}
	var currentLive *enrollment.ClusterStorageHeadroom
	h, err := clusterStorageHeadroomHandler(f.bundle, requests, Config{DataDir: dataDir}, func() *enrollment.ClusterStorageHeadroom {
		return currentLive
	})
	if err != nil {
		t.Fatal(err)
	}

	parseCert := func(pair tls.Certificate) *x509.Certificate {
		t.Helper()
		c, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	admittedCert := parseCert(f.requesterPair)
	revokedCert := parseCert(f.otherPair)

	// 1. Missing TLS peer certificate -> 403.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, enrollment.ClusterStorageHeadroomPath, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing cert: status=%d, want 403", rec.Code)
	}

	// 2. Unadmitted / revoked member certificate -> 403.
	req := httptest.NewRequest(http.MethodPost, enrollment.ClusterStorageHeadroomPath, nil)
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{revokedCert}}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("revoked cert: status=%d, want 403", rec.Code)
	}

	// 3. Admitted cert with live callback returning non-nil -> returns live value.
	currentLive = liveVal
	req = httptest.NewRequest(http.MethodPost, enrollment.ClusterStorageHeadroomPath, nil)
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{admittedCert}}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("live answer: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var liveResp enrollment.ClusterStorageHeadroomResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &liveResp); err != nil || liveResp.StorageHeadroom == nil ||
		liveResp.StorageHeadroom.Level != "low" || liveResp.StorageHeadroom.AvailableBytes != liveVal.AvailableBytes {
		t.Fatalf("live response = %+v, err=%v", liveResp, err)
	}

	// 4. Admitted cert with live callback returning nil -> falls back to statfs sampling.
	currentLive = nil
	req = httptest.NewRequest(http.MethodPost, enrollment.ClusterStorageHeadroomPath, nil)
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{admittedCert}}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback answer: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var fbResp enrollment.ClusterStorageHeadroomResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &fbResp); err != nil || fbResp.StorageHeadroom == nil ||
		fbResp.StorageHeadroom.TotalBytes <= 0 || fbResp.StorageHeadroom.SampledAt.IsZero() {
		t.Fatalf("fallback response = %+v, err=%v", fbResp, err)
	}
}
