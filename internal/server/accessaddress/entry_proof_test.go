package accessaddress

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testEd25519Key(t *testing.T) (ed25519.PrivateKey, []byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return priv, spki, SPKIFingerprint(spki)
}

func TestSingleEntryProofAndVerification(t *testing.T) {
	resp := NewSingleProofResponder(nil)
	nonce := "0123456789abcdef0123456789abcdef"

	// Invalid nonces return 400.
	for _, bad := range []string{"", "short", "zzzzzzzzzzzzzzzz", strings.Repeat("a", 65)} {
		rec := httptest.NewRecorder()
		resp.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, EntryProofPath+"?nonce="+bad, nil))
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("nonce %q: status=%d cache=%q body=%s", bad, rec.Code, rec.Header().Get("Cache-Control"), rec.Body)
		}
	}

	// Valid single-node proof verifies with same key, fails with another process's key.
	rec := httptest.NewRecorder()
	resp.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, EntryProofPath+"?nonce="+nonce, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body)
	}
	var wire ProofResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Kind != "single" || wire.Proof == "" || wire.Key != "" || wire.Ready != nil {
		t.Fatalf("unexpected single wire: %+v", wire)
	}
	v, err := VerifyProof(t.Context(), nonce, wire, ProofVerifierConfig{SingleNodeKey: resp.SingleKey()})
	if err != nil || !v.Valid {
		t.Fatalf("verify same key = (%+v, %v), want valid", v, err)
	}
	other := NewSingleProofResponder(nil)
	v, err = VerifyProof(t.Context(), nonce, wire, ProofVerifierConfig{SingleNodeKey: other.SingleKey()})
	if err != nil || v.Valid || v.Reason != "other_platform" {
		t.Fatalf("verify other key = (%+v, %v), want other_platform", v, err)
	}
}

func TestMemberEntryProofWireAndVerificationCases(t *testing.T) {
	priv, spki, fp := testEd25519Key(t)
	var gen uint64 = 5
	ready := true
	refusal := ""
	responder := NewMemberProofResponder(MemberSigner{
		Key:        func() (ed25519.PrivateKey, []byte, bool) { return priv, spki, true },
		Generation: func() uint64 { return gen },
		Readiness:  func() (bool, string) { return ready, refusal },
	}, nil)

	nonce := "abcdef0123456789abcdef0123456789"
	rec := httptest.NewRecorder()
	responder.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, EntryProofPath+"?nonce="+nonce, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	raw := rec.Body.String()
	if strings.Contains(raw, "CERTIFICATE") || strings.Contains(raw, "cert") {
		t.Fatalf("member proof must never include a certificate: %s", raw)
	}
	var wire ProofResponse
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		t.Fatal(err)
	}
	decodedSPKI, err := base64.StdEncoding.DecodeString(wire.Key)
	if err != nil || SPKIFingerprint(decodedSPKI) != fp {
		t.Fatalf("SPKI fingerprint mismatch: got %q want %q", SPKIFingerprint(decodedSPKI), fp)
	}

	admitted := AdmittedMember{ID: 1, Name: "member-1", KeyFingerprint: fp, Voter: true}
	cfg := ProofVerifierConfig{
		ClusterMode:     true,
		LocalGeneration: func(context.Context) (uint64, error) { return 5, nil },
		LookupByFingerprint: func(_ context.Context, got string) (AdmittedMember, bool, error) {
			if got == fp {
				return admitted, true, nil
			}
			return AdmittedMember{}, false, nil
		},
	}

	// Happy path.
	v, err := VerifyProof(t.Context(), nonce, wire, cfg)
	if err != nil || !v.Valid || v.MemberID != 1 || !v.Ready || !v.Voter {
		t.Fatalf("valid member proof = (%+v, %v)", v, err)
	}

	// Bad signature -> proof_invalid.
	tampered := wire
	tampered.Signature = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	if v, _ := VerifyProof(t.Context(), nonce, tampered, cfg); v.Valid || v.Reason != "proof_invalid" {
		t.Fatalf("tampered sig = %+v, want proof_invalid", v)
	}

	// Unknown fingerprint -> other_platform.
	unknownCfg := cfg
	unknownCfg.LookupByFingerprint = func(context.Context, string) (AdmittedMember, bool, error) {
		return AdmittedMember{}, false, nil
	}
	if v, _ := VerifyProof(t.Context(), nonce, wire, unknownCfg); v.Valid || v.Reason != "other_platform" {
		t.Fatalf("unknown fp = %+v, want other_platform", v)
	}

	// Revoked member -> other_platform.
	revokedCfg := cfg
	revokedCfg.LookupByFingerprint = func(context.Context, string) (AdmittedMember, bool, error) {
		m := admitted
		m.Revoked = true
		return m, true, nil
	}
	if v, _ := VerifyProof(t.Context(), nonce, wire, revokedCfg); v.Valid || v.Reason != "other_platform" {
		t.Fatalf("revoked member = %+v, want other_platform", v)
	}

	// Lower generation -> superseded_generation.
	higherGenCfg := cfg
	higherGenCfg.LocalGeneration = func(context.Context) (uint64, error) { return 6, nil }
	if v, _ := VerifyProof(t.Context(), nonce, wire, higherGenCfg); v.Valid || v.Reason != "superseded_generation" {
		t.Fatalf("superseded generation = %+v, want superseded_generation", v)
	}
}

func TestEntryProofRateLimitsAndPreRegisteredNonceBypass(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	responder := NewSingleProofResponder(nil)
	responder.SetClock(func() time.Time { return now })

	call := func(ip, nonce string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, EntryProofPath+"?nonce="+nonce, nil)
		req.RemoteAddr = ip + ":12345"
		rec := httptest.NewRecorder()
		responder.ServeHTTP(rec, req)
		return rec
	}

	// Per-source burst is 100; 101st from same source gets 429 + Retry-After: 1.
	for i := 0; i < 100; i++ {
		if rec := call("10.0.0.1", "0123456789abcdef"); rec.Code != http.StatusOK {
			t.Fatalf("call %d = %d, want 200", i, rec.Code)
		}
	}
	if rec := call("10.0.0.1", "0123456789abcdef"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("101st same-source call = %d Retry-After=%q, want 429/1", rec.Code, rec.Header().Get("Retry-After"))
	}

	// Saturate global budget (500 total) across distinct sources.
	for s := 2; s <= 6; s++ {
		for i := 0; i < 100; i++ {
			_ = call(fmt.Sprintf("10.0.0.%d", s), "0123456789abcdef")
		}
	}
	if rec := call("10.0.0.99", "0123456789abcdef"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("saturated global call = %d, want 429", rec.Code)
	}

	// Pre-registered checker nonce bypasses rate limit completely, once.
	checkerNonce := "feedfacecafebeef0123456789abcdef"
	responder.RegisterNonces([]string{checkerNonce})
	if rec := call("10.0.0.99", checkerNonce); rec.Code != http.StatusOK {
		t.Fatalf("pre-registered nonce call = %d, want 200", rec.Code)
	}
	// Second use of the same nonce is no longer pre-registered -> 429.
	if rec := call("10.0.0.99", checkerNonce); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("reused pre-registered nonce = %d, want 429", rec.Code)
	}

	// Pre-registered nonce expires after 15 s.
	expNonce := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	responder.RegisterNonces([]string{expNonce})
	now = now.Add(16 * time.Second)
	// Saturate again at the new timestamp so rate limit is active.
	for s := 1; s <= 6; s++ {
		for i := 0; i < 100; i++ {
			_ = call(fmt.Sprintf("10.1.0.%d", s), "0123456789abcdef")
		}
	}
	if rec := call("10.1.0.99", expNonce); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expired pre-registered nonce = %d, want 429", rec.Code)
	}

	// Table cap of 64 evicts oldest first.
	first := fmt.Sprintf("%032x", 1)
	batch := make([]string, 65)
	for i := range batch {
		batch[i] = fmt.Sprintf("%032x", i+1)
	}
	responder.RegisterNonces(batch)
	if rec := call("10.1.0.99", first); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("evicted 1st of 65 nonces = %d, want 429", rec.Code)
	}
	if rec := call("10.1.0.99", batch[64]); rec.Code != http.StatusOK {
		t.Fatalf("65th nonce = %d, want 200", rec.Code)
	}

	// LRU source table is bounded at 4096 entries.
	lim := newProofRateLimiter(func() time.Time { return now })
	for i := 0; i < maxRateSources+200; i++ {
		lim.allow(fmt.Sprintf("192.168.%d.%d", i/256, i%256))
	}
	if len(lim.sources) != maxRateSources || lim.lru.Len() != maxRateSources {
		t.Fatalf("source table len=%d lru=%d, want %d", len(lim.sources), lim.lru.Len(), maxRateSources)
	}
}

func TestServeMemberEntryAddressesAndExpandListeners(t *testing.T) {
	responder := NewSingleProofResponder(nil)
	expanded := ExpandAgentListeners([]string{"0.0.0.0:8800", "10.0.0.11:9800", "127.0.0.1:8800"}, "10.0.0.11")
	wantListeners := []string{"10.0.0.11:8800", "10.0.0.11:9800", "127.0.0.1:8800"}
	if strings.Join(expanded, ",") != strings.Join(wantListeners, ",") {
		t.Fatalf("expanded = %v, want %v", expanded, wantListeners)
	}

	body, _ := json.Marshal(MemberEntryAddressesRequest{
		IPs:    []string{"10.0.0.99", "10.0.0.11"},
		Nonces: []string{"1111111111111111", "2222222222222222", "3333333333333333", "4444444444444444"},
	})
	rec := httptest.NewRecorder()
	ServeMemberEntryAddresses(
		rec,
		httptest.NewRequest(http.MethodPost, MemberEntryAddressesPath, bytes.NewReader(body)),
		responder,
		func() []string { return expanded },
		func() ([]net.IP, error) { return []net.IP{net.ParseIP("10.0.0.11"), net.ParseIP("10.0.0.99")}, nil },
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	var ans MemberEntryAddressesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if len(ans.HeldIPs) != 2 || ans.HeldIPs[0] != "10.0.0.11" || ans.HeldIPs[1] != "10.0.0.99" {
		t.Fatalf("held_ips = %v", ans.HeldIPs)
	}
	// Only first 3 nonces are pre-registered.
	if !responder.consumePreRegisteredNonce("3333333333333333") || responder.consumePreRegisteredNonce("4444444444444444") {
		t.Fatal("expected first 3 nonces registered and 4th ignored")
	}
}

func TestPinSetUnionTTLAuditDiff(t *testing.T) {
	pins := NewPinSet()
	t0 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	d1 := pins.Merge([]string{"fp1"}, t0)
	if !d1.Changed() || len(d1.Added) != 1 || d1.Added[0] != "fp1" || len(d1.Removed) != 0 {
		t.Fatalf("d1 = %+v", d1)
	}
	// Repeat same pin -> no change.
	d2 := pins.Merge([]string{"fp1"}, t0.Add(time.Hour))
	if d2.Changed() || len(d2.Active) != 1 {
		t.Fatalf("d2 = %+v, want unchanged", d2)
	}
	// Union second pin -> both active.
	d3 := pins.Merge([]string{"fp2"}, t0.Add(2*time.Hour))
	if !d3.Changed() || len(d3.Active) != 2 || len(d3.Added) != 1 || d3.Added[0] != "fp2" {
		t.Fatalf("d3 = %+v", d3)
	}
	// After 25h from t0+1h, fp1 is evicted when fp2 is seen again.
	d4 := pins.Merge([]string{"fp2"}, t0.Add(26*time.Hour))
	if !d4.Changed() || len(d4.Removed) != 1 || d4.Removed[0] != "fp1" || len(d4.Active) != 1 || d4.Active[0] != "fp2" {
		t.Fatalf("d4 = %+v", d4)
	}
}
