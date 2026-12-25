//go:build linux && dqlite

package app

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
)

func TestMemberEntryProofStaysLocalAndAnswersWhenClosed(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}

	gate := newBusinessHandlerGate()
	gate.requireMaterialEligibility() // Closed (no material proof installed yet).
	responder := accessaddress.NewMemberProofResponder(accessaddress.MemberSigner{
		Key:        func() (ed25519.PrivateKey, []byte, bool) { return priv, spki, true },
		Generation: func() uint64 { return 3 },
		Readiness:  gate.readinessVerdict,
	}, nil)
	gate.entryProof = responder

	// Closed gate answers GET /api/v1/entry-proof with 200 and ready=false + refusal code.
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, accessaddress.EntryProofPath+"?nonce=0123456789abcdef", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("closed gate entry-proof = %d %s, want 200", rec.Code, rec.Body)
	}
	var proof accessaddress.ProofResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &proof); err != nil {
		t.Fatal(err)
	}
	if proof.Kind != "member" || proof.Generation != 3 || proof.Ready == nil || *proof.Ready || proof.Refusal == "" {
		t.Fatalf("closed gate proof = %+v, want member gen=3 ready=false with refusal", proof)
	}

	// memberForward.wrap answers /api/v1/entry-proof locally without forwarding to leader.
	var forwarded atomic.Bool
	f := routedForward(t, 2, closedPort(t))
	f.entryProof = responder
	f.agentListeners = func() []string { return []string{"10.0.0.11:8800"} }
	wrapped := f.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Store(true)
		w.WriteHeader(http.StatusTeapot)
	}))
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, accessaddress.EntryProofPath+"?nonce=abcdef0123456789", nil))
	if rec.Code != http.StatusOK || forwarded.Load() {
		t.Fatalf("memberForward entry-proof = %d forwarded=%t, want 200 local", rec.Code, forwarded.Load())
	}
	if !memberProbe(httptest.NewRequest(http.MethodGet, accessaddress.EntryProofPath, nil)) {
		t.Fatal("entry-proof must be classified as memberProbe")
	}

	// Public listener rejects /_member/entry-addresses with 404.
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, accessaddress.MemberEntryAddressesPath, bytes.NewReader([]byte(`{"ips":["127.0.0.1"]}`))))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("public /_member/entry-addresses = %d, want 404", rec.Code)
	}

	// Member route own-call serves /_member/entry-addresses with agent listeners.
	rec = httptest.NewRecorder()
	f.serveOwn(rec, httptest.NewRequest(http.MethodPost, accessaddress.MemberEntryAddressesPath, bytes.NewReader([]byte(`{"ips":["127.0.0.1"],"nonces":["0123456789abcdef"]}`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("member route /_member/entry-addresses = %d %s, want 200", rec.Code, rec.Body)
	}
	var ans accessaddress.MemberEntryAddressesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if len(ans.AgentListeners) != 1 || ans.AgentListeners[0] != "10.0.0.11:8800" {
		t.Fatalf("agent_listeners = %v", ans.AgentListeners)
	}
}
