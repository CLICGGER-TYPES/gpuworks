//go:build linux && dqlite

package app

import (
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func closedStartupPeerJoinRoutes(digest string) []struct {
	name string
	path string
	body string
} {
	return []struct {
		name string
		path string
		body string
	}{
		{name: "catalog-index", path: enrollment.CatalogPackagesPath},
		{name: "catalog-package", path: enrollment.CatalogPackagesPath + "/" + digest},
		{name: "transport-policy", path: enrollment.TransportPolicyPath},
		{name: "transport-authorization", path: enrollment.TransportAuthorizationPath},
		{name: "membership", path: enrollment.ClusterMembershipPath},
		{name: "enrollment-origin", path: enrollment.ClusterEnrollmentOriginPath, body: `{"origin":"https://127.0.0.1:9911"}`},
		{name: "bootstrap-secrets", path: enrollment.SecretsPath},
		{name: "certificate-renewal", path: enrollment.ClusterCertificateRenewalPath, body: `{"csr_pem":"placeholder"}`},
		{name: "admission-member-id", path: enrollment.AdmissionMemberIDPath, body: `{"member_id":"15"}`},
		{name: "baseline", path: enrollment.BaselinePath, body: `{}`},
		{name: "clear-address", path: enrollment.ClearAddressPath, body: `{"member_id":"15"}`},
		{name: "member-leave", path: enrollment.MemberLeavePath, body: `{"own_id":"15"}`},
		{name: "replacement", path: enrollment.ReplacementPath, body: `{"own_id":"15"}`},
	}
}

func assertRetryableStartupUnavailable(t *testing.T, route string, resp *http.Response, body []byte, secretMarker string) {
	t.Helper()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("%s: status=%d body=%q; want 503", route, resp.StatusCode, body)
	}
	if got := resp.Header.Get("Retry-After"); got != strconv.Itoa(proto.ConnectRetryAfterSeconds) {
		t.Fatalf("%s: Retry-After=%q, want %d", route, got, proto.ConnectRetryAfterSeconds)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("%s: unexpected caching/security headers: %v", route, resp.Header)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("%s: Content-Type=%q, want application/json", route, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("X-Gpuworks-Material-Member") != "" {
		t.Fatalf("%s: leaked material member header: %v", route, resp.Header)
	}
	if strings.Contains(string(body), "PRIVATE KEY") || (secretMarker != "" && strings.Contains(string(body), secretMarker)) {
		t.Fatalf("%s: leaked secret material in 503 response", route)
	}
	var wire struct {
		Code  string `json:"code"`
		Error string `json:"error"`
		Retry bool   `json:"retry"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("%s: invalid JSON refusal body %q: %v", route, body, err)
	}
	if wire.Code != api.ErrorClusterUnavailable || !wire.Retry || wire.Error == "" {
		t.Fatalf("%s: refusal body=%+v, want code=%s retry=true", route, wire, api.ErrorClusterUnavailable)
	}
}

func TestClosedStartupPeerJoinRoutesReturnRetryable503(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, mode := range []string{"active-peer", "pending-joiner", "follower"} {
		t.Run(mode, func(t *testing.T) {
			f, s := newClosedDiscoveryRouteFixture(t)
			f.bundle.master = "closed-startup-secret-marker"
			switch mode {
			case "pending-joiner":
				// Requester is admitted in cluster_admissions, not yet in live Raft members.
				s.members = []store.ClusterTransportMember{s.members[0], s.members[2]}
			case "follower":
				s.proof.LeaderID = 11
			}
			before := append([]store.ClusterAdmission(nil), s.admissions...)
			server := startClosedDiscoveryFixture(t, f, s)
			client := f.client(t, &f.requesterPair)

			routes := closedStartupPeerJoinRoutes(digest)
			for _, rt := range routes {
				resp, body, err := closedFactsRouteRequest(t, client, server, http.MethodPost, rt.path, rt.body)
				if err != nil {
					t.Fatalf("%s: request failed: %v", rt.name, err)
				}
				assertRetryableStartupUnavailable(t, rt.name, resp, body, f.bundle.master)

				// Every peer/join route is POST-only; GET must not be served or 404.
				getResp, getBody, err := closedFactsRouteRequest(t, client, server, http.MethodGet, rt.path, "")
				if err != nil || getResp.StatusCode != http.StatusMethodNotAllowed {
					t.Fatalf("%s GET: response=%v body=%q err=%v, want 405", rt.name, getResp, getBody, err)
				}

				// Query parameters are rejected with 400.
				qResp, qBody, err := closedFactsRouteRequest(t, client, server, http.MethodPost, rt.path+"?probe=1", rt.body)
				if err != nil || qResp.StatusCode != http.StatusBadRequest {
					t.Fatalf("%s query: response=%v body=%q err=%v, want 400", rt.name, qResp, qBody, err)
				}
			}

			// Invalid catalog digest is rejected with 400 for an authenticated peer.
			badDigest, badBody, err := closedFactsRouteRequest(t, client, server, http.MethodPost, enrollment.CatalogPackagesPath+"/not-a-digest", "")
			if err != nil || badDigest.StatusCode != http.StatusBadRequest {
				t.Fatalf("invalid catalog digest: response=%v body=%q err=%v, want 400", badDigest, badBody, err)
			}

			// Unknown and public/business routes remain 404.
			for _, probe := range []struct {
				method, path string
			}{
				{http.MethodPost, "/_cluster/unknown"},
				{http.MethodGet, "/api/v1/settings"},
				{http.MethodPost, "/api/v1/cluster/enrollment/certificate"},
			} {
				resp, body, err := closedFactsRouteRequest(t, client, server, probe.method, probe.path, "")
				if err != nil || resp.StatusCode != http.StatusNotFound {
					t.Fatalf("%s %s: response=%v body=%q err=%v, want 404", probe.method, probe.path, resp, body, err)
				}
			}

			if !reflect.DeepEqual(before, s.admissions) || server.materialReceiver != nil || s.calls != 0 {
				t.Fatal("startup join denial mutated admissions, assembled material receiver, or queried quorum facts")
			}
		})
	}
}

func TestClosedStartupPeerJoinRoutesRejectUnauthorizedCallers(t *testing.T) {
	digest := strings.Repeat("a", 64)
	probePaths := []string{
		enrollment.CatalogPackagesPath,
		enrollment.CatalogPackagesPath + "/" + digest,
		enrollment.TransportPolicyPath,
		enrollment.TransportAuthorizationPath,
		enrollment.ClusterMembershipPath,
		enrollment.ClusterEnrollmentOriginPath,
		enrollment.SecretsPath,
		enrollment.ClusterCertificateRenewalPath,
		enrollment.AdmissionMemberIDPath,
		enrollment.BaselinePath,
		enrollment.ClearAddressPath,
		enrollment.MemberLeavePath,
		enrollment.ReplacementPath,
	}

	for _, mode := range []string{"unadmitted", "revoked", "requester-address", "provider-address", "identity", "busy", "missing-certificate", "wrong-ca"} {
		t.Run(mode, func(t *testing.T) {
			f, s := newClosedDiscoveryRouteFixture(t)
			f.bundle.master = "closed-startup-secret-marker"
			pair := &f.requesterPair
			want := http.StatusForbidden
			switch mode {
			case "unadmitted":
				pair = &f.unknownPair
			case "revoked":
				now := time.Now().UTC()
				s.admissions[1].RevokedAt = &now
			case "requester-address":
				s.admissions[1].Address = "127.0.0.2:9911"
			case "provider-address":
				s.members[0].Address = "127.0.0.2:9910"
			case "identity":
				s.expected.ClusterID = strings.Repeat("b", 32)
			case "busy":
				s.err = errors.New("native session is classifying or closing")
				want = http.StatusServiceUnavailable
			case "missing-certificate":
				pair = nil
			case "wrong-ca":
				pair = &newClosedFactsTLSFixture(t).requesterPair
			}
			server := startClosedDiscoveryFixture(t, f, s)
			client := f.client(t, pair)

			for _, path := range probePaths {
				resp, body, err := closedFactsRouteRequest(t, client, server, http.MethodPost, path, "")
				if mode == "missing-certificate" || mode == "wrong-ca" {
					if err == nil {
						t.Fatalf("%s: invalid TLS caller got HTTP response %v %q", path, resp, body)
					}
					continue
				}
				if err != nil || resp.StatusCode != want {
					t.Fatalf("%s: response=%v body=%q err=%v want=%d", path, resp, body, err, want)
				}
				if want == http.StatusServiceUnavailable {
					assertRetryableStartupUnavailable(t, path, resp, body, f.bundle.master)
				} else if resp.Header.Get("Retry-After") != "" || strings.Contains(string(body), f.bundle.master) || strings.Contains(string(body), "PRIVATE KEY") {
					t.Fatalf("%s: rejected caller got Retry-After or secret leak: headers=%v body=%q", path, resp.Header, body)
				}
			}

			// Unadmitted caller on invalid catalog digest must still be rejected with 403, not 400.
			if mode == "unadmitted" {
				resp, body, err := closedFactsRouteRequest(t, client, server, http.MethodPost, enrollment.CatalogPackagesPath+"/invalid", "")
				if err != nil || resp.StatusCode != http.StatusForbidden {
					t.Fatalf("unadmitted invalid digest: response=%v body=%q err=%v, want 403", resp, body, err)
				}
			}
		})
	}

	// Direct invocation without a client certificate must return 401 (never 503).
	t.Run("handler-without-tls-returns-401", func(t *testing.T) {
		f, s := newClosedDiscoveryRouteFixture(t)
		router := chi.NewRouter()
		registerClosedMaterialUnavailable(router, f.bundle, s, newMaterialRequestTracker(), nil)
		for _, path := range probePaths {
			req := httptest.NewRequest(http.MethodPost, path, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s without TLS: status=%d body=%q, want 401", path, rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Retry-After") != "" {
				t.Fatalf("%s without TLS set Retry-After=%q", path, rec.Header().Get("Retry-After"))
			}
		}
	})
}

func TestClosedStartupJoinClientsRecognizeRetryable503(t *testing.T) {
	f, s := newClosedDiscoveryRouteFixture(t)
	now := time.Now().UTC()
	joinKey, err := identity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := identity.NewMemberCSR(joinKey)
	if err != nil {
		t.Fatal(err)
	}
	joinFP, err := identity.CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	joinCert, err := f.bundle.issuer.IssueMember(csr, joinFP, "127.0.0.1:9914", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s.admissions = append(s.admissions, store.ClusterAdmission{
		KeyFingerprint: joinFP,
		Address:        "127.0.0.1:9914",
		InvitationHash: strings.Repeat("3", 64),
	})

	server := startClosedDiscoveryFixture(t, f, s)
	endpoint := "https://" + server.Addr() + "/api/v1/cluster/enrollment/certificate"
	client, err := enrollment.NewClient(endpoint, f.bundle.info.ClusterID, f.bundle.info.CAFingerprint, f.bundle.info.Protocol)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	digest := strings.Repeat("a", 64)
	ctx := t.Context()

	calls := []struct {
		name string
		call func() error
	}{
		{"FetchCatalogIndex", func() error { _, err := client.FetchCatalogIndex(ctx, joinCert, joinKey); return err }},
		{"FetchCatalogPackage", func() error { _, err := client.FetchCatalogPackage(ctx, joinCert, joinKey, digest); return err }},
		{"FetchTransportPolicy", func() error { _, err := client.FetchTransportPolicy(ctx, joinCert, joinKey); return err }},
		{"FetchTransportAuthorization", func() error {
			_, err := client.FetchTransportAuthorization(ctx, joinCert, joinKey, f.serverKey)
			return err
		}},
		{"FetchClusterMembership", func() error { _, err := client.FetchClusterMembership(ctx, joinCert, joinKey); return err }},
		{"FetchClusterMembershipWithPeerKey", func() error {
			_, _, err := client.FetchClusterMembershipWithPeerKey(ctx, joinCert, joinKey)
			return err
		}},
		{"RegisterClusterEnrollmentOrigin", func() error {
			return client.RegisterClusterEnrollmentOrigin(ctx, joinCert, joinKey, "https://127.0.0.1:9914", f.serverKey)
		}},
		{"FetchSecrets", func() error { _, err := client.FetchSecrets(ctx, joinCert, joinKey); return err }},
		{"RenewClusterCertificate", func() error {
			_, err := client.RenewClusterCertificate(ctx, joinCert, joinKey, f.bundle.trust, f.serverKey, now)
			return err
		}},
		{"RecordAdmissionMemberID", func() error {
			_, err := client.RecordAdmissionMemberID(ctx, joinCert, joinKey, 15)
			return err
		}},
		{"FetchBaselinePage", func() error { _, err := client.FetchBaselinePage(ctx, joinCert, joinKey, ""); return err }},
		{"ClearClusterAddress", func() error {
			_, err := client.ClearClusterAddress(ctx, joinCert, joinKey, 15)
			return err
		}},
		{"LeaveClusterMembership", func() error {
			_, err := client.LeaveClusterMembership(ctx, joinCert, joinKey, 15)
			return err
		}},
		{"RequestClusterReplacement", func() error {
			_, err := client.RequestClusterReplacement(ctx, joinCert, joinKey, 15)
			return err
		}},
	}

	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			var status *enrollment.StatusError
			if !errors.As(err, &status) {
				t.Fatalf("%s: err=%v (%T), want *enrollment.StatusError", tc.name, err, err)
			}
			if status.Code != http.StatusServiceUnavailable || !status.Unavailable() {
				t.Fatalf("%s: status=%+v, want retryable 503 Unavailable()", tc.name, status)
			}
			if status.ProductCode != api.ErrorClusterUnavailable {
				t.Fatalf("%s: product_code=%q, want %s", tc.name, status.ProductCode, api.ErrorClusterUnavailable)
			}
		})
	}

	// Verify retryUnavailable retries on the real 503 until the retry budget elapses
	// rather than aborting after a single attempt (as 404 did).
	t.Run("retryUnavailable-retries-real-503", func(t *testing.T) {
		quickCatalogRetries(t, 40*time.Millisecond)
		attempts := 0
		_, err := retryUnavailable(ctx, func() (enrollment.CatalogPackageIndex, error) {
			attempts++
			return client.FetchCatalogIndex(ctx, joinCert, joinKey)
		})
		var status *enrollment.StatusError
		if !errors.As(err, &status) || !status.Unavailable() {
			t.Fatalf("err=%v, want retryable 503", err)
		}
		if attempts < 2 {
			t.Fatalf("attempts=%d, want >= 2 retries on 503", attempts)
		}
	})

	// Unadmitted caller receives 403 and is NOT retried by retryUnavailable.
	t.Run("retryUnavailable-aborts-on-403", func(t *testing.T) {
		quickCatalogRetries(t, 5*time.Second)
		unadmittedKey, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		unadmittedCSR, err := identity.NewMemberCSR(unadmittedKey)
		if err != nil {
			t.Fatal(err)
		}
		unadmittedFP, err := identity.CSRKeyFingerprint(unadmittedCSR)
		if err != nil {
			t.Fatal(err)
		}
		unadmittedCert, err := f.bundle.issuer.IssueMember(unadmittedCSR, unadmittedFP, "127.0.0.1:9915", now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		// Ensure unadmitted cert is a valid single-cert PEM for enrollment.Client.
		if _, err := tls.X509KeyPair(unadmittedCert, unadmittedKey); err != nil {
			t.Fatal(err)
		}
		if block, _ := pem.Decode(unadmittedCert); block == nil {
			t.Fatal("expected PEM certificate")
		}
		attempts := 0
		_, err = retryUnavailable(ctx, func() (enrollment.ClusterMembershipSnapshot, error) {
			attempts++
			return client.FetchClusterMembership(ctx, unadmittedCert, unadmittedKey)
		})
		var status *enrollment.StatusError
		if !errors.As(err, &status) || status.Code != http.StatusForbidden || status.Unavailable() {
			t.Fatalf("unadmitted err=%v, want non-retryable 403", err)
		}
		if attempts != 1 {
			t.Fatalf("unadmitted attempts=%d, want 1 (no retry on 403)", attempts)
		}
	})
}
