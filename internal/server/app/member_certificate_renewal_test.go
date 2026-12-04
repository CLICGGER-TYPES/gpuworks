//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// renewalCluster is a seed that issues renewals on its production enrollment
// handler, over real TLS, from a real store.
type renewalCluster struct {
	now       time.Time
	clusterID string
	pin       string
	ca        []byte
	caKey     []byte
	authority *identity.Authority
	trust     *identity.Trust
	store     *store.Store
	admin     uint
	seedKey   string
	server    *httptest.Server
	requests  atomic.Int64
	// lastClient is the client certificate of the latest request.
	lastClient atomic.Pointer[x509.Certificate]
}

func newRenewalCluster(t *testing.T) *renewalCluster {
	t.Helper()
	c := &renewalCluster{now: time.Now().UTC(), clusterID: strings.Repeat("c", 32)}
	var err error
	c.ca, c.caKey, err = identity.NewAuthority(c.clusterID, c.now)
	caKey := c.caKey
	if err != nil {
		t.Fatal(err)
	}
	if c.pin, err = identity.CertificateFingerprint(c.ca); err != nil {
		t.Fatal(err)
	}
	if c.authority, err = identity.LoadAuthority(c.ca, caKey, c.clusterID, c.pin, c.now); err != nil {
		t.Fatal(err)
	}
	if c.trust, err = identity.NewTrust(c.ca, c.clusterID, c.pin, c.now); err != nil {
		t.Fatal(err)
	}
	if c.store, err = store.Open(filepath.Join(t.TempDir(), "renewal.db"), bus.New()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.store.Close() })
	if _, err := c.store.InitializeClusterIdentity(t.Context(), store.ClusterIdentity{ClusterID: c.clusterID, CAFingerprint: c.pin, Protocol: store.ClusterProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	seedCertificate, seedKey, seedFingerprint := c.issue(t, nil, "127.0.0.1:9910", identity.MemberLifetime)
	c.seedKey = seedFingerprint
	if _, err := c.store.InitializeClusterSeedAdmission(t.Context(), c.clusterID, seedFingerprint, "127.0.0.1:9910"); err != nil {
		t.Fatal(err)
	}
	// The administrator memberAdminSession signs in as.
	if _, _, _, err := c.store.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	admin, err := c.store.AuthenticateUser("admin", "gpuworks-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	c.admin = admin.ID
	pair, err := tls.X509KeyPair(append(bytes.Clone(seedCertificate), c.ca...), seedKey)
	if err != nil {
		t.Fatal(err)
	}
	config, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}, c.ca)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("renewal-master", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bundle := &enrollmentBundle{info: EnrollmentInfo{ClusterID: c.clusterID, CAFingerprint: c.pin, Protocol: store.ClusterProtocolVersion, PublicURL: "https://127.0.0.1:9910"}, issuer: c.authority, tls: config, trust: c.trust, ca: c.ca}
	public, err := api.ClusterEnrollmentRouter(t.Context(), api.ClusterEnrollmentDeps{Store: c.store, Signer: signer, Issuer: c.authority, PublicURL: bundle.info.PublicURL})
	if err != nil {
		t.Fatal(err)
	}
	handler := enrollmentMaterialHandler(bundle, c.store, public, nil)
	c.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == enrollment.ClusterCertificateRenewalPath {
			c.requests.Add(1)
		}
		if r.TLS != nil && len(r.TLS.PeerCertificates) != 0 {
			c.lastClient.Store(r.TLS.PeerCertificates[0])
		}
		handler.ServeHTTP(w, r)
	}))
	c.server.TLS = config
	c.server.StartTLS()
	t.Cleanup(c.server.Close)
	return c
}

// issue makes a member certificate for key (a new key when nil).
func (c *renewalCluster) issue(t *testing.T, key []byte, address string, lifetime time.Duration) ([]byte, []byte, string) {
	t.Helper()
	var err error
	if key == nil {
		if key, err = identity.NewMemberKey(); err != nil {
			t.Fatal(err)
		}
	}
	csr, err := identity.NewMemberCSR(key)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := identity.CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := c.authority.IssueMember(csr, fingerprint, address, c.now, lifetime)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, key, fingerprint
}

// join admits a member at address and returns its installed enrollment
// bundle, holding a certificate issued for certificateAddress with lifetime.
func (c *renewalCluster) join(t *testing.T, address, certificateAddress string, lifetime time.Duration) *enrollmentBundle {
	t.Helper()
	certificate, key, fingerprint := c.issue(t, nil, certificateAddress, lifetime)
	_, token, err := c.store.IssueClusterInvitation(t.Context(), c.clusterID, c.admin, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.store.ClaimClusterInvitation(t.Context(), c.clusterID, token, fingerprint, address); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	materials := filepath.Join(dataDir, enrollmentDirectory)
	helper := filepath.Join(dataDir, "gpuworks.db.dqlite.helper-tls")
	for _, dir := range []string{materials, helper} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string][]byte{filepath.Join(materials, "server.pem"): certificate, filepath.Join(materials, "server.key"): key, filepath.Join(helper, "cert.pem"): certificate, filepath.Join(helper, "key.pem"): key} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	member, err := identity.NewMemberCertificate(c.trust, certificate, key, c.now, identity.MemberCertificateOptions{Path: filepath.Join(materials, "server.pem"), Chain: true})
	if err != nil {
		t.Fatal(err)
	}
	config, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: member.GetCertificate, GetClientCertificate: member.GetClientCertificate}, c.ca)
	if err != nil {
		t.Fatal(err)
	}
	return &enrollmentBundle{info: EnrollmentInfo{ClusterID: c.clusterID, CAFingerprint: c.pin, Protocol: store.ClusterProtocolVersion}, dataDir: dataDir, tls: config, trust: c.trust, ca: c.ca, member: member}
}

// renewer is the member's production renewer, asking the seed, with its
// clock set by the test.
func (c *renewalCluster) renewer(t *testing.T, bundle *enrollmentBundle, clock *time.Time, log *bytes.Buffer) *memberCertificateRenewer {
	t.Helper()
	r := newMemberCertificateRenewer(bundle, c.store, Config{DataDir: bundle.dataDir}, slog.New(slog.NewTextHandler(log, nil)))
	r.now = func() time.Time { return *clock }
	r.issuer = func(context.Context) (string, string, error) { return c.server.URL, c.seedKey, nil }
	return r
}

// presentedBy completes one handshake with a listener using config, as the
// enrollment listener does, and returns the certificate it presented.
func presentedBy(t *testing.T, config *tls.Config) *x509.Certificate {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", config.Clone())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	served := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.(*tls.Conn).HandshakeContext(t.Context())
			_ = conn.Close()
		}
		served <- err
	}()
	conn, err := tls.Dial("tcp", listener.Addr().String(), &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	presented := conn.ConnectionState().PeerCertificates[0]
	_ = conn.Close()
	<-served
	return presented
}

func TestAJoinedMemberRenewsItsCertificateAndPresentsItWithoutRestart(t *testing.T) {
	c := newRenewalCluster(t)
	// The state every joined member was left in: a thirty-day certificate.
	member := c.join(t, "127.0.0.1:9911", "127.0.0.1:9911", 30*24*time.Hour)
	before := member.leaf()
	if got := presentedBy(t, member.tls); !got.Equal(before) {
		t.Fatal("the member's listener does not present its installed certificate")
	}
	clock := c.now.Add(29 * 24 * time.Hour)
	var log bytes.Buffer
	renewer := c.renewer(t, member, &clock, &log)
	wait, err := renewer.check(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	after := member.leaf()
	if after.Equal(before) || after.NotAfter.Sub(c.now) < identity.MemberLifetime-time.Hour || wait != certificateRenewalCheckInterval {
		t.Fatalf("renewal not taken: not_after %s, next look in %s", after.NotAfter, wait)
	}
	for _, path := range []string{filepath.Join(member.dataDir, enrollmentDirectory, "server.pem"), filepath.Join(member.dataDir, "gpuworks.db.dqlite.helper-tls", "cert.pem")} {
		installed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if leaf, err := identity.ParseMemberCertificate(installed); err != nil || !leaf.Equal(after) {
			t.Fatalf("%s does not hold the renewal: %v", path, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%s is not private after installation: %v", path, err)
		}
	}
	if got := presentedBy(t, member.tls); !got.Equal(after) {
		t.Fatal("the member's listener still presents the previous certificate after renewal")
	}
	// Another bundle reading the same file, as a business generation does,
	// takes the renewal on its next use.
	other, err := identity.NewMemberCertificate(c.trust, mustPEM(t, before), member.member.KeyPEM(), c.now, identity.MemberCertificateOptions{Path: filepath.Join(member.dataDir, enrollmentDirectory, "server.pem")})
	if err != nil {
		t.Fatal(err)
	}
	if !other.Leaf().Equal(after) {
		t.Fatal("a second reader of the installed file did not take the renewal")
	}
	if !strings.Contains(log.String(), "member certificate renewed") || c.requests.Load() != 1 {
		t.Fatalf("requests %d, log %s", c.requests.Load(), log.String())
	}
	// Renewed, the certificate is not due again for two thirds of a lifetime.
	if wait, err := renewer.check(t.Context()); err != nil || c.requests.Load() != 1 || wait != certificateRenewalCheckInterval {
		t.Fatalf("a renewed certificate was renewed again: %v %d", err, c.requests.Load())
	}
}

func mustPEM(t *testing.T, certificate *x509.Certificate) []byte {
	t.Helper()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
}

func TestARenewalIsRefusedToAMemberThatIsNoLongerAdmittedAsItsCertificateSays(t *testing.T) {
	c := newRenewalCluster(t)
	revoked := c.join(t, "127.0.0.1:9912", "127.0.0.1:9912", 30*24*time.Hour)
	moved := c.join(t, "127.0.0.1:9913", "127.0.0.2:9913", 30*24*time.Hour)
	if _, err := c.store.RevokeClusterAdmission(t.Context(), c.clusterID, revoked.member.KeyFingerprint()); err != nil {
		t.Fatal(err)
	}
	for name, member := range map[string]*enrollmentBundle{"revoked": revoked, "address differs": moved} {
		t.Run(name, func(t *testing.T) {
			before := member.leaf()
			clock := c.now.Add(time.Hour)
			var log bytes.Buffer
			_, err := c.renewer(t, member, &clock, &log).check(t.Context())
			if !errors.Is(err, enrollment.ErrCertificateRenewalRefused) {
				t.Fatalf("err = %v", err)
			}
			if !member.leaf().Equal(before) {
				t.Fatal("a refused renewal changed the presented certificate")
			}
			installed, err := os.ReadFile(filepath.Join(member.dataDir, enrollmentDirectory, "server.pem"))
			if err != nil || !bytes.Equal(installed, mustPEM(t, before)) {
				t.Fatalf("a refused renewal changed the installed file: %v", err)
			}
		})
	}
	// The refusal is a product code the member reports, and the logged line
	// names it.
	var log bytes.Buffer
	clock := c.now.Add(time.Hour)
	renewer := c.renewer(t, revoked, &clock, &log)
	_, err := renewer.check(t.Context())
	renewer.reportFailure(err, 1, renewalRetryWait(1))
	if !strings.Contains(log.String(), "member certificate renewal refused") || !strings.Contains(log.String(), api.ErrorClusterCertificateRenewalRefused) {
		t.Fatalf("refusal log = %s", log.String())
	}
}

func TestAnExpiredMemberCertificateIsNotRenewedAndSaysHowToRecover(t *testing.T) {
	c := newRenewalCluster(t)
	member := c.join(t, "127.0.0.1:9914", "127.0.0.1:9914", 30*24*time.Hour)
	clock := member.leaf().NotAfter.Add(time.Second)
	var log bytes.Buffer
	renewer := c.renewer(t, member, &clock, &log)
	_, err := renewer.check(t.Context())
	if !errors.Is(err, errMemberCertificateExpired) || c.requests.Load() != 0 {
		t.Fatalf("expired certificate: err=%v requests=%d", err, c.requests.Load())
	}
	renewer.reportFailure(err, 1, renewalRetryWait(1))
	if !strings.Contains(log.String(), "re-join this member with a new invitation") || !strings.Contains(log.String(), "level=ERROR") {
		t.Fatalf("expiry log = %s", log.String())
	}
}

func TestRenewalWaitsUntilItIsDueAndBacksOffAfterFailures(t *testing.T) {
	c := newRenewalCluster(t)
	member := c.join(t, "127.0.0.1:9915", "127.0.0.1:9915", identity.MemberLifetime)
	leaf := member.leaf()
	due := leaf.NotAfter.Add(-identity.MemberRenewalWindow)
	clock := c.now
	var log bytes.Buffer
	renewer := c.renewer(t, member, &clock, &log)
	if wait, err := renewer.check(t.Context()); err != nil || wait != certificateRenewalCheckInterval || c.requests.Load() != 0 {
		t.Fatalf("fresh certificate: wait %s err %v requests %d", wait, err, c.requests.Load())
	}
	clock = due.Add(-5 * time.Hour)
	if wait, err := renewer.check(t.Context()); err != nil || wait != 5*time.Hour || c.requests.Load() != 0 {
		t.Fatalf("five hours before the window: wait %s err %v requests %d", wait, err, c.requests.Load())
	}
	clock = due.Add(time.Second)
	if _, err := renewer.check(t.Context()); err != nil || c.requests.Load() != 1 || member.leaf().Equal(leaf) {
		t.Fatalf("inside the window: err %v requests %d", err, c.requests.Load())
	}
	renewer.issuer = func(context.Context) (string, string, error) { return "", "", errors.New("no leader") }
	clock = member.leaf().NotAfter.Add(-time.Hour)
	if _, err := renewer.check(t.Context()); err == nil || !strings.Contains(err.Error(), "no leader") {
		t.Fatalf("unavailable issuer: %v", err)
	}
	for failures, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 7: time.Hour, 50: time.Hour} {
		if got := renewalRetryWait(failures); got != want {
			t.Errorf("wait after %d failures = %s want %s", failures, got, want)
		}
	}
}

func TestTheRenewalRouteAuthenticatesTheMemberAndTakesOnlyItsCSR(t *testing.T) {
	c := newRenewalCluster(t)
	member := c.join(t, "127.0.0.1:9916", "127.0.0.1:9916", 30*24*time.Hour)
	stranger := c.join(t, "127.0.0.1:9917", "127.0.0.1:9917", 30*24*time.Hour)
	unknownCertificate, unknownKey, _ := c.issue(t, nil, "127.0.0.1:9918", time.Hour)
	csrOf := func(key []byte) string {
		csr, err := identity.NewMemberCSR(key)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(enrollment.ClusterCertificateRenewalRequest{CSRPEM: string(csr)})
		return string(body)
	}
	client := func(certificate tls.Certificate, present bool) *http.Client {
		config, err := identity.EnrollmentTLSConfig(c.clusterID, c.pin, "127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		if present {
			config.Certificates = []tls.Certificate{certificate}
		}
		transport := &http.Transport{TLSClientConfig: config}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Timeout: 10 * time.Second}
	}
	unknownPair, err := tls.X509KeyPair(unknownCertificate, unknownKey)
	if err != nil {
		t.Fatal(err)
	}
	memberClient := client(member.member.Certificate(), true)
	for _, tc := range []struct {
		name   string
		client *http.Client
		method string
		path   string
		body   string
		status int
		code   string
	}{
		{"no member certificate", client(tls.Certificate{}, false), http.MethodPost, enrollment.ClusterCertificateRenewalPath, csrOf(member.member.KeyPEM()), http.StatusForbidden, api.ErrorClusterCertificateRenewalRefused},
		{"never admitted", client(unknownPair, true), http.MethodPost, enrollment.ClusterCertificateRenewalPath, csrOf(unknownKey), http.StatusForbidden, api.ErrorClusterCertificateRenewalRefused},
		{"another member's CSR", memberClient, http.MethodPost, enrollment.ClusterCertificateRenewalPath, csrOf(stranger.member.KeyPEM()), http.StatusBadRequest, api.ErrorClusterRequestInvalid},
		{"unknown field", memberClient, http.MethodPost, enrollment.ClusterCertificateRenewalPath, `{"csr_pem":"x","lifetime_seconds":1}`, http.StatusBadRequest, api.ErrorClusterRequestInvalid},
		{"query", memberClient, http.MethodPost, enrollment.ClusterCertificateRenewalPath + "?lifetime=1", csrOf(member.member.KeyPEM()), http.StatusBadRequest, api.ErrorClusterRequestInvalid},
		{"oversized", memberClient, http.MethodPost, enrollment.ClusterCertificateRenewalPath, `{"csr_pem":"` + strings.Repeat("a", enrollment.MaxCertificateRenewalRequest) + `"}`, http.StatusBadRequest, api.ErrorClusterRequestInvalid},
		{"read", memberClient, http.MethodGet, enrollment.ClusterCertificateRenewalPath, "", http.StatusMethodNotAllowed, ""},
		{"renewed", memberClient, http.MethodPost, enrollment.ClusterCertificateRenewalPath, csrOf(member.member.KeyPEM()), http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := http.NewRequest(tc.method, c.server.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			response, err := tc.client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if response.StatusCode != tc.status || (tc.code != "" && !strings.Contains(string(body), `"code":"`+tc.code+`"`)) {
				t.Fatalf("status %d want %d, body %s", response.StatusCode, tc.status, body)
			}
			if tc.status != http.StatusOK {
				return
			}
			var renewed enrollment.ClusterCertificateRenewalResponse
			decoder := json.NewDecoder(bytes.NewReader(body))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&renewed); err != nil {
				t.Fatalf("renewal wire %s: %v", body, err)
			}
			leaf, err := identity.ParseMemberCertificate([]byte(renewed.CertificatePEM))
			if err != nil {
				t.Fatal(err)
			}
			key, err := c.trust.VerifyMember(leaf, time.Now().UTC())
			if err != nil || key != member.member.KeyFingerprint() || leaf.VerifyHostname("127.0.0.1") != nil || len(leaf.IPAddresses)+len(leaf.DNSNames) != 1 {
				t.Fatalf("renewal identity: %v", err)
			}
			// The lifetime runs from the issuer's clock; the start is backdated
			// by MemberIssueBackdate, but never before the authority's own.
			if left := time.Until(leaf.NotAfter); left > identity.MemberLifetime || left < identity.MemberLifetime-time.Minute {
				t.Fatalf("renewal lasts %s from now", left)
			}
			wantStart := time.Now().UTC().Add(-identity.MemberIssueBackdate)
			// NewAuthority starts the authority five minutes before c.now.
			if authority := c.now.Add(-5 * time.Minute); wantStart.Before(authority) {
				wantStart = authority
			}
			if leaf.NotBefore.After(time.Now()) || leaf.NotBefore.Sub(wantStart).Abs() > time.Minute {
				t.Fatalf("renewal starts at %s, want about %s", leaf.NotBefore, wantStart)
			}
		})
	}
}

func TestMemberHealthSaysWhenTheMemberCertificateExpires(t *testing.T) {
	c := newRenewalCluster(t)
	member := c.join(t, "127.0.0.1:9919", "127.0.0.1:9919", 30*24*time.Hour)
	signer, token := memberAdminSession(t, c.store, "certificate-expiry")
	refusals := &businessRefusals{recoveryEvery: time.Nanosecond}
	refusals.log.Store(slog.New(slog.NewTextHandler(io.Discard, nil)))
	app := &App{store: c.store}
	app.ha = &memberRuntime{business: app, bundle: member, refusals: refusals}
	entry := app.memberHandler(api.Router(api.Deps{Store: c.store, AuthSigner: signer, Health: api.HealthHooks{MemberAnswers: app.memberHealthAnswers()}}))
	want := `"certificate_expires_at":"` + member.leaf().NotAfter.UTC().Format(time.RFC3339) + `"`
	if got := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token); got.Code != http.StatusOK || strings.Count(got.Body.String(), want) != 1 {
		t.Fatalf("authenticated health lacks %s: %d %s", want, got.Code, got.Body.String())
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz"} {
		if anonymous := requestMemberEntry(entry, http.MethodGet, path, ""); strings.Contains(anonymous.Body.String(), "certificate_expires_at") {
			t.Fatalf("%s without a token exposed the certificate expiry: %s", path, anonymous.Body.String())
		}
	}
	// A database process still presenting an earlier certificate is what
	// runs out first, so that is the expiry the member reports.
	clock := c.now.Add(29 * 24 * time.Hour)
	var log bytes.Buffer
	renewer := c.renewer(t, member, &clock, &log)
	earlier := member.leaf()
	renewer.database = earlier
	if _, err := renewer.check(t.Context()); err != nil {
		t.Fatal(err)
	}
	renewer.database = earlier
	app.ha.(*memberRuntime).certificates = new(atomic.Pointer[memberCertificateRenewer])
	app.ha.(*memberRuntime).certificates.Store(renewer)
	if got := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token); !strings.Contains(got.Body.String(), want) {
		t.Fatalf("health does not report the database process's earlier certificate: %s", got.Body.String())
	}
	renewer.database = nil
	renewed := `"certificate_expires_at":"` + member.leaf().NotAfter.UTC().Format(time.RFC3339) + `"`
	if got := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token); !strings.Contains(got.Body.String(), renewed) {
		t.Fatalf("health does not report the renewed certificate: %s", got.Body.String())
	}
}

// installEnrollment writes a member's complete enrollment material, as
// cluster-init or a join leaves it, so the bundle is read the production way.
func (c *renewalCluster) installEnrollment(t *testing.T, member *enrollmentBundle) {
	t.Helper()
	dir := filepath.Join(member.dataDir, enrollmentDirectory)
	master := []byte("renewal-master-secret")
	settings, err := json.Marshal(EnrollmentInfo{ClusterID: c.clusterID, CAFingerprint: c.pin, Protocol: store.ClusterProtocolVersion, ListenAddress: "127.0.0.1:9443", PublicURL: "https://127.0.0.1:9443"})
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{
		filepath.Join(member.dataDir, "master.key"): master,
		filepath.Join(dir, "config.json"):           settings,
		filepath.Join(dir, "ca.pem"):                c.ca,
		filepath.Join(dir, "ca.key"):                c.caKey,
		filepath.Join(dir, "master.binding"):        enrollmentMasterBinding(c.caKey, master),
	} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAMemberReadFromItsFilesPresentsItsRenewalOnTheNextMemberRequest(t *testing.T) {
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	c := newRenewalCluster(t)
	joined := c.join(t, "127.0.0.1:9920", "127.0.0.1:9920", 30*24*time.Hour)
	c.installEnrollment(t, joined)
	bundle, err := readEnrollmentBundle(joined.dataDir, false)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.member == nil || len(bundle.tls.Certificates) != 0 || bundle.tls.GetCertificate == nil {
		t.Fatal("the production bundle pins a fixed certificate")
	}
	client, err := memberMaterialClient(bundle, c.server.URL, c.seedKey)
	if err != nil {
		t.Fatal(err)
	}
	ask := func() *x509.Certificate {
		t.Helper()
		client.CloseIdleConnections()
		response, err := client.Post(c.server.URL+"/_cluster/unknown", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return c.lastClient.Load()
	}
	before := bundle.leaf()
	if got := ask(); got == nil || !got.Equal(before) {
		t.Fatal("the member request did not present the member certificate")
	}
	clock := c.now.Add(29 * 24 * time.Hour)
	var log bytes.Buffer
	if _, err := c.renewer(t, bundle, &clock, &log).check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ask(); got == nil || got.Equal(before) || !got.Equal(bundle.leaf()) {
		t.Fatal("the next member request did not present the renewal")
	}
	// A bundle read again, as each business generation reads it, presents
	// the renewal too.
	again, err := readEnrollmentBundle(joined.dataDir, false)
	if err != nil {
		t.Fatal(err)
	}
	if !again.leaf().Equal(bundle.leaf()) || !presentedBy(t, again.tls).Equal(bundle.leaf()) {
		t.Fatal("a bundle read after the renewal does not present it")
	}
}
