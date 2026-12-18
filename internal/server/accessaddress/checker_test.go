package accessaddress

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func findCheckItem(items []CheckItem, code string) (CheckItem, bool) {
	for _, it := range items {
		if it.Code == code {
			return it, true
		}
	}
	return CheckItem{}, false
}

func TestCheckerSingleNodePassAndErrorCodes(t *testing.T) {
	responder := NewSingleProofResponder(nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == EntryProofPath {
			responder.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	checker := NewChecker(CheckerDeps{
		SampleGap:          5 * time.Millisecond,
		LocalResponder:     responder,
		Verifier:           ProofVerifierConfig{SingleNodeKey: responder.SingleKey()},
		CheckBusinessReads: func(context.Context) error { return nil },
	})

	// Happy path with trailing slash normalization.
	res := checker.Check(t.Context(), srv.URL+"/")
	if !res.OK || res.URL != srv.URL {
		t.Fatalf("expected OK, got %+v", res)
	}

	// Step 1: invalid URL.
	res = checker.Check(t.Context(), "ftp://bad.example")
	if res.OK {
		t.Fatal("expected invalid URL to fail")
	}
	if _, ok := findCheckItem(res.Items, messages.ErrorAccessAddressInvalid); !ok {
		t.Fatalf("want ACCESS_ADDRESS_INVALID, got %+v", res.Items)
	}

	// Step 2: lookup failed.
	failLookup := NewChecker(CheckerDeps{
		SampleGap: 5 * time.Millisecond,
		LookupIP:  func(context.Context, string) ([]net.IPAddr, error) { return nil, errors.New("nxdomain") },
	})
	res = failLookup.Check(t.Context(), "https://missing.invalid")
	if _, ok := findCheckItem(res.Items, messages.ErrorAccessAddressLookupFailed); !ok {
		t.Fatalf("want ACCESS_ADDRESS_LOOKUP_FAILED, got %+v", res.Items)
	}

	// Step 5: foreign service answering 200 (like /healthz on another app) -> not_gpuworks.
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	t.Cleanup(foreign.Close)
	res = checker.Check(t.Context(), foreign.URL)
	if it, ok := findCheckItem(res.Items, messages.ErrorAccessAddressNotThisPlatform); !ok || it.Params["reason"] != "not_gpuworks" {
		t.Fatalf("want not_gpuworks, got %+v", res.Items)
	}

	// Step 5: connect refused -> unreachable(connect).
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closedAddr := ln.Addr().String()
	_ = ln.Close()
	res = checker.Check(t.Context(), "http://"+closedAddr)
	if it, ok := findCheckItem(res.Items, messages.ErrorAccessAddressUnreachable); !ok || it.Params["reason"] != "connect" {
		t.Fatalf("want unreachable connect, got %+v", res.Items)
	}

	// Step 5: untrusted TLS cert -> unreachable(tls).
	tlsSrv := httptest.NewTLSServer(responder)
	t.Cleanup(tlsSrv.Close)
	res = checker.Check(t.Context(), tlsSrv.URL)
	if it, ok := findCheckItem(res.Items, messages.ErrorAccessAddressUnreachable); !ok || it.Params["reason"] != "tls" {
		t.Fatalf("want unreachable tls, got %+v", res.Items)
	}

	// Trusted TLS cert passes and records SPKI pin.
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	tlsChecker := NewChecker(CheckerDeps{
		SampleGap:      5 * time.Millisecond,
		LocalResponder: responder,
		TLSConfig:      func() *tls.Config { return &tls.Config{RootCAs: pool} },
		Verifier:       ProofVerifierConfig{SingleNodeKey: responder.SingleKey()},
	})
	res = tlsChecker.Check(t.Context(), tlsSrv.URL)
	if !res.OK || len(res.ObservedPins) != 1 {
		t.Fatalf("trusted TLS check = %+v", res)
	}

	// Step 6: single-node business read failure -> ACCESS_ADDRESS_HOLDER_NOT_READY.
	badReads := NewChecker(CheckerDeps{
		SampleGap:          5 * time.Millisecond,
		LocalResponder:     responder,
		Verifier:           ProofVerifierConfig{SingleNodeKey: responder.SingleKey()},
		CheckBusinessReads: func(context.Context) error { return errors.New("db down") },
	})
	res = badReads.Check(t.Context(), srv.URL)
	if it, ok := findCheckItem(res.Items, messages.ErrorAccessAddressHolderNotReady); !ok || it.Params["refusal"] != proto.RefusalBusinessReadsUnavailable {
		t.Fatalf("want holder_not_ready, got %+v", res.Items)
	}

	// Warning: http URL with https nodes staying still passes and emits ACCESS_ADDRESS_HTTPS_NODES_STAY.
	httpWarnChecker := NewChecker(CheckerDeps{
		SampleGap:       5 * time.Millisecond,
		LocalResponder:  responder,
		Verifier:        ProofVerifierConfig{SingleNodeKey: responder.SingleKey()},
		CountHTTPSNodes: func(context.Context) int { return 3 },
	})
	res = httpWarnChecker.Check(t.Context(), srv.URL)
	if !res.OK || res.HTTPSNodes != 3 {
		t.Fatalf("expected OK with https_nodes_stay warning, got %+v", res)
	}
	if it, ok := findCheckItem(res.Items, messages.ErrorAccessAddressHTTPSNodesStay); !ok || it.Status != proto.CheckWarn || it.Params["count"] != 3 {
		t.Fatalf("want warn ACCESS_ADDRESS_HTTPS_NODES_STAY count=3, got %+v", res.Items)
	}
}

func TestCheckerClusterScenarios(t *testing.T) {
	priv1, spki1, fp1 := testEd25519Key(t)
	priv2, spki2, fp2 := testEd25519Key(t)

	ready1, refusal1 := true, ""
	resp1 := NewMemberProofResponder(MemberSigner{
		Key:        func() (ed25519.PrivateKey, []byte, bool) { return priv1, spki1, true },
		Generation: func() uint64 { return 2 },
		Readiness:  func() (bool, string) { return ready1, refusal1 },
	}, nil)
	resp2 := NewMemberProofResponder(MemberSigner{
		Key:        func() (ed25519.PrivateKey, []byte, bool) { return priv2, spki2, true },
		Generation: func() uint64 { return 2 },
		Readiness:  func() (bool, string) { return true, "" },
	}, nil)

	var calls atomic.Int32
	roundRobin := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if roundRobin && calls.Add(1)%2 == 0 {
			resp2.ServeHTTP(w, r)
			return
		}
		resp1.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	parsedSrv, _ := url.Parse(srv.URL)
	srvHostPort := parsedSrv.Host

	admissions := map[string]AdmittedMember{
		fp1: {ID: 1, Name: "member-1", KeyFingerprint: fp1, Voter: true},
		fp2: {ID: 2, Name: "member-2", KeyFingerprint: fp2, Voter: true},
	}
	members := []ClusterMemberInfo{{ID: 1, Name: "member-1"}, {ID: 2, Name: "member-2"}}

	makeClusterChecker := func(query func(context.Context, ClusterMemberInfo, MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error)) *Checker {
		return NewChecker(CheckerDeps{
			SampleGap: 5 * time.Millisecond,
			Verifier: ProofVerifierConfig{
				ClusterMode:     true,
				LocalGeneration: func(context.Context) (uint64, error) { return 2, nil },
				LookupByFingerprint: func(_ context.Context, fp string) (AdmittedMember, bool, error) {
					m, ok := admissions[fp]
					return m, ok, nil
				},
			},
			VotingMembers:    func(context.Context) ([]ClusterMemberInfo, error) { return members, nil },
			QueryMemberEntry: query,
		})
	}

	// Mixed member versions (404) -> ACCESS_ADDRESS_MEMBERS_MIXED.
	res := makeClusterChecker(func(_ context.Context, m ClusterMemberInfo, _ MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		if m.ID == 2 {
			return MemberEntryAddressesResponse{}, ErrMemberEntryUnknown
		}
		return MemberEntryAddressesResponse{}, nil
	}).Check(t.Context(), srv.URL)
	if _, ok := findCheckItem(res.Items, messages.ErrorAccessAddressMembersMixed); !ok {
		t.Fatalf("want ACCESS_ADDRESS_MEMBERS_MIXED, got %+v", res.Items)
	}

	// Member's own agent listener -> ACCESS_ADDRESS_IS_MEMBER; different port passes.
	res = makeClusterChecker(func(_ context.Context, m ClusterMemberInfo, _ MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		if m.ID == 1 {
			return MemberEntryAddressesResponse{AgentListeners: []string{srvHostPort}}, nil
		}
		return MemberEntryAddressesResponse{}, nil
	}).Check(t.Context(), srv.URL)
	if it, ok := findCheckItem(res.Items, messages.ErrorAccessAddressIsMember); !ok || it.Params["member"] != "member-1" {
		t.Fatalf("want ACCESS_ADDRESS_IS_MEMBER, got %+v", res.Items)
	}

	// Same IP, different port -> external LB on same host passes!
	res = makeClusterChecker(func(_ context.Context, m ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		resp1.RegisterNonces(req.Nonces)
		resp2.RegisterNonces(req.Nonces)
		return MemberEntryAddressesResponse{AgentListeners: []string{"127.0.0.1:9999"}}, nil
	}).Check(t.Context(), srv.URL)
	if !res.OK {
		t.Fatalf("same IP different port should pass, got %+v", res)
	}

	// External entry (0 holders) with responses from multiple ready members passes.
	roundRobin = true
	res = makeClusterChecker(func(_ context.Context, _ ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		resp1.RegisterNonces(req.Nonces)
		resp2.RegisterNonces(req.Nonces)
		return MemberEntryAddressesResponse{}, nil
	}).Check(t.Context(), srv.URL)
	if !res.OK || res.Holder != "" {
		t.Fatalf("external entry multi-responder should pass, got %+v", res)
	}

	// VIP held by 1 member, but responses flap between members -> ACCESS_ADDRESS_HOLDER_UNSTABLE.
	res = makeClusterChecker(func(_ context.Context, m ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		resp1.RegisterNonces(req.Nonces)
		resp2.RegisterNonces(req.Nonces)
		if m.ID == 1 {
			return MemberEntryAddressesResponse{HeldIPs: req.IPs}, nil
		}
		return MemberEntryAddressesResponse{}, nil
	}).Check(t.Context(), srv.URL)
	if _, ok := findCheckItem(res.Items, messages.ErrorAccessAddressHolderUnstable); !ok {
		t.Fatalf("want ACCESS_ADDRESS_HOLDER_UNSTABLE, got %+v", res.Items)
	}

	// VIP held by 1 member consistently -> PASS with Holder="member-1".
	roundRobin = false
	res = makeClusterChecker(func(_ context.Context, m ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		resp1.RegisterNonces(req.Nonces)
		if m.ID == 1 {
			return MemberEntryAddressesResponse{HeldIPs: req.IPs}, nil
		}
		return MemberEntryAddressesResponse{}, nil
	}).Check(t.Context(), srv.URL)
	if !res.OK || res.Holder != "member-1" {
		t.Fatalf("want OK with Holder=member-1, got %+v", res)
	}

	// VIP held by 2 members -> ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL.
	res = makeClusterChecker(func(_ context.Context, _ ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		resp1.RegisterNonces(req.Nonces)
		return MemberEntryAddressesResponse{HeldIPs: req.IPs}, nil
	}).Check(t.Context(), srv.URL)
	if _, ok := findCheckItem(res.Items, messages.ErrorAccessAddressVIPHeldBySeveral); !ok {
		t.Fatalf("want ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL, got %+v", res.Items)
	}

	// One member unreachable -> ACCESS_ADDRESS_CHECK_INCOMPLETE.
	res = makeClusterChecker(func(_ context.Context, m ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		if m.ID == 2 {
			return MemberEntryAddressesResponse{}, errors.New("connection refused")
		}
		resp1.RegisterNonces(req.Nonces)
		return MemberEntryAddressesResponse{}, nil
	}).Check(t.Context(), srv.URL)
	if _, ok := findCheckItem(res.Items, messages.ErrorAccessAddressCheckIncomplete); !ok {
		t.Fatalf("want ACCESS_ADDRESS_CHECK_INCOMPLETE, got %+v", res.Items)
	}

	// Unready responder -> ACCESS_ADDRESS_HOLDER_NOT_READY.
	ready1, refusal1 = false, "clock_skew"
	res = makeClusterChecker(func(_ context.Context, _ ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error) {
		resp1.RegisterNonces(req.Nonces)
		return MemberEntryAddressesResponse{}, nil
	}).Check(t.Context(), srv.URL)
	if it, ok := findCheckItem(res.Items, messages.ErrorAccessAddressHolderNotReady); !ok || it.Params["refusal"] != "clock_skew" {
		t.Fatalf("want ACCESS_ADDRESS_HOLDER_NOT_READY(clock_skew), got %+v", res.Items)
	}
}

func newDistinctTLSServer(t *testing.T, h http.Handler) (*httptest.Server, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, cert
}

func TestCheckerSeveralKeysWarningAndServiceAudit(t *testing.T) {
	responder := NewSingleProofResponder(nil)
	srv1, cert1 := newDistinctTLSServer(t, responder)
	srv2, cert2 := newDistinctTLSServer(t, responder)

	pool := x509.NewCertPool()
	pool.AddCert(cert1)
	pool.AddCert(cert2)

	var seq atomic.Int32
	addr1 := srv1.Listener.Addr().String()
	addr2 := srv2.Listener.Addr().String()
	checker := NewChecker(CheckerDeps{
		SampleGap:      5 * time.Millisecond,
		LocalResponder: responder,
		TLSConfig:      func() *tls.Config { return &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"} },
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			target := addr1
			if seq.Add(1)%2 == 0 {
				target = addr2
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
		Verifier: ProofVerifierConfig{SingleNodeKey: responder.SingleKey()},
	})

	var auditBuf bytes.Buffer
	saved := ""
	svc := NewService(ServiceDeps{
		Log:     slog.New(slog.NewJSONHandler(&auditBuf, nil)),
		Checker: checker,
		ReadSaved: func() (string, bool, error) {
			return saved, saved != "", nil
		},
		SaveURL: func(_ context.Context, u string) (int, error) {
			saved = u
			return 0, nil
		},
		ClearURL: func(context.Context) error {
			saved = ""
			return nil
		},
	})

	outcome, ok, err := svc.Save(t.Context(), srv1.URL, "admin")
	if err != nil || !ok {
		t.Fatalf("Save = (%+v, %t, %v)", outcome, ok, err)
	}
	if outcome.PinCount != 2 {
		t.Fatalf("PinCount = %d, want 2", outcome.PinCount)
	}
	if it, found := findCheckItem(outcome.Check.Items, messages.ErrorAccessAddressSeveralKeys); !found || it.Status != proto.CheckWarn || it.Params["count"] != 2 {
		t.Fatalf("want warn ACCESS_ADDRESS_SEVERAL_KEYS(2), got %+v", outcome.Check.Items)
	}
	if !strings.Contains(auditBuf.String(), `"action":"access_address.pins_changed"`) || !strings.Contains(auditBuf.String(), `"action":"access_address.saved"`) {
		t.Fatalf("expected pin change and save audits, got %s", auditBuf.String())
	}

	// Clear audits and clears state.
	if err := svc.Clear(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	if saved != "" || len(svc.Pins()) != 0 {
		t.Fatalf("expected cleared state, saved=%q pins=%v", saved, svc.Pins())
	}
}

func TestNormalizeURLMixedCaseCanonical(t *testing.T) {
	norm, parsed, reason, ok := NormalizeURL("HTTPS://GPU.Example.COM:8443/prefix/")
	if !ok || reason != "" || norm != "https://gpu.example.com:8443/prefix" || parsed.Host != "gpu.example.com:8443" {
		t.Fatalf("NormalizeURL mixed-case = (%q, %v, %q, %t)", norm, parsed, reason, ok)
	}
	if got := CanonicalURL("HTTP://Node-01.LOCAL:8800/"); got != "http://node-01.local:8800" {
		t.Fatalf("CanonicalURL = %q", got)
	}
}
