//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// stallingMaterialBody gives its first bytes, tells reached, and then fails
// once release is closed: a push in flight when the receiver withdraws.
type stallingMaterialBody struct {
	first   []byte
	sent    bool
	reached chan struct{}
	release chan struct{}
}

func (b *stallingMaterialBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		close(b.reached)
		return copy(p, b.first), nil
	}
	<-b.release
	return 0, io.ErrUnexpectedEOF
}

// firstReadHook runs hook once, before the first read of r.
type firstReadHook struct {
	r      io.Reader
	hook   func()
	hooked bool
}

func (h *firstReadHook) Read(p []byte) (int, error) {
	if !h.hooked {
		h.hooked = true
		h.hook()
	}
	return h.r.Read(p)
}

// GWKS-1094: a member that withdraws its material requests while it takes a
// push answers 503 labelled as reaching no verdict, with
// MATERIAL_TRANSFER_INTERRUPTED, instead of a 422; a push it no longer
// admits is labelled the same way instead of an unlabelled 503. The sender
// takes either as an unreachable member, never as a verdict (ADR 0148
// decision 9). A push that fails ends only the transit it was admitted
// under (ADR 0148 decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialPushTheReceiverWithdrawsIsNoVerdict ./internal/server/app
func TestMaterialPushTheReceiverWithdrawsIsNoVerdict(t *testing.T) {
	f := newHolderGateFixture(t)
	requests := newMaterialRequestTracker()
	router := chi.NewRouter()
	registerEnrollmentMaterialReceiver(router, f.bundle, f.st, f.receiver, requests)
	body := []byte("held batch input")
	digest := materialTestDigest(body)
	push := func(reader io.Reader) *http.Request {
		r := holderRouteRequest(f.seed, http.MethodPost, materialReplicaPath+"/"+digest, nil)
		r.Body = io.NopCloser(reader)
		r.ContentLength = int64(len(body))
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set(materialHoldHeader, materialHoldMajority)
		return r
	}
	interrupted := func(name string, w *httptest.ResponseRecorder, code string) {
		t.Helper()
		if w.Code != http.StatusServiceUnavailable || w.Header().Get(materialRefusalHeader) != materialRefusalInterrupted || w.Header().Get(materialManifestRefusalHeader) != code {
			t.Fatalf("%s: HTTP %d %v, want 503 labelled %s with code %q", name, w.Code, w.Header(), materialRefusalInterrupted, code)
		}
		status := newMaterialReceiverStatus(w.Result(), "push refused")
		if !peerUnreachable(status) || materialPassOutcomeOf(status) != passPendingUnreachable || materialReplicationFailureInvalidates(status) {
			t.Fatalf("%s: the sender took the refusal as a verdict: outcome %s", name, materialPassOutcomeOf(status))
		}
		want := code
		if want == "" {
			want = messages.ErrorMaterialManifestInterrupted
		}
		if status.Code() != want {
			t.Fatalf("%s: sender code %q, want %q", name, status.Code(), want)
		}
	}

	// Withdrawn while the bytes arrive.
	stall := &stallingMaterialBody{first: body[:4], reached: make(chan struct{}), release: make(chan struct{})}
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		router.ServeHTTP(w, push(stall))
	}()
	<-stall.reached
	requests.CloseAdmissions()
	close(stall.release)
	<-done
	interrupted("withdrawn mid-transfer", w, messages.ErrorMaterialTransferInterrupted)
	// The body names the code with the digest its copy shows.
	var answer struct {
		Code   string            `json:"code"`
		Params map[string]string `json:"params"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer.Code != messages.ErrorMaterialTransferInterrupted || answer.Params["digest"] != digest {
		t.Fatalf("withdrawn mid-transfer: body %q (%v), want the code with the digest %s", w.Body, err, digest)
	}

	// Not admitted any more.
	w = httptest.NewRecorder()
	router.ServeHTTP(w, push(bytes.NewReader(body)))
	interrupted("withdrawn before the transfer", w, "")

	// A receive failure while the member still takes requests stays a
	// refusal of the bytes, unlabelled.
	if err := requests.Reopen(); err != nil {
		t.Fatal(err)
	}
	// A request whose context already ended is answered the same way, not
	// with an empty 200.
	canceled := push(bytes.NewReader(body))
	ctx, cancel := context.WithCancel(canceled.Context())
	cancel()
	w = httptest.NewRecorder()
	router.ServeHTTP(w, canceled.WithContext(ctx))
	interrupted("a request that ended before it ran", w, "")
	failing := &stallingMaterialBody{first: body[:4], reached: make(chan struct{}), release: make(chan struct{})}
	close(failing.release)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, push(failing))
	if w.Code != http.StatusUnprocessableEntity || w.Header().Get(materialRefusalHeader) != "" {
		t.Fatalf("a torn push to a member still taking requests: HTTP %d %v, want an unlabelled 422", w.Code, w.Header())
	}
	if status := newMaterialReceiverStatus(w.Result(), "push refused"); peerUnreachable(status) {
		t.Fatal("a torn push was taken as an unreachable member")
	}
	// A majority hold is served back to its pusher only once its bytes are
	// verified: none of the pushes above left one, a whole push does.
	heldForSender := func() bool {
		holders := f.receiver.Holders()
		return holders.HeldFor(f.seedKey, digest, time.Now())
	}
	if heldForSender() {
		t.Fatal("pushes that did not complete left a hold served to their pusher")
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, push(bytes.NewReader(body)))
	if w.Code != http.StatusCreated || !heldForSender() {
		t.Fatalf("a whole majority push: HTTP %d %q, held for its pusher %v; want 201 and held", w.Code, w.Body, heldForSender())
	}

	// A push that fails ends only the transit it was admitted under: a
	// newer manifest the sender pushed while it was in flight stands.
	olderBody := []byte("an entry of the sender's older manifest")
	older := materialTestDigest(olderBody)
	f.receiver.Holders().RecordTransit(f.seedKey, materialTestDigest([]byte("the sender's older manifest")),
		materialManifest{Files: []materialManifestFile{{Class: MaterialAgentOverride, SHA256: older}}}, time.Now())
	torn := &stallingMaterialBody{first: olderBody[:4], reached: make(chan struct{}), release: make(chan struct{})}
	stale := holderRouteRequest(f.seed, http.MethodPost, materialReplicaPath+"/"+older, nil)
	stale.Body = io.NopCloser(torn)
	stale.ContentLength = int64(len(olderBody))
	stale.Header.Set("Content-Type", "application/octet-stream")
	w = httptest.NewRecorder()
	done = make(chan struct{})
	go func() {
		defer close(done)
		router.ServeHTTP(w, stale)
	}()
	<-torn.reached
	newer := materialTestDigest([]byte("an entry of the sender's newer manifest"))
	f.receiver.Holders().RecordTransit(f.seedKey, materialTestDigest([]byte("the sender's newer manifest")),
		materialManifest{Files: []materialManifestFile{{Class: MaterialAgentOverride, SHA256: newer}}}, time.Now())
	close(torn.release)
	<-done
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a torn push of the older transit: HTTP %d %q, want 422", w.Code, w.Body)
	}
	if !f.receiver.Holders().TransitFrom(f.seedKey, newer, time.Now()) {
		t.Fatal("a push of the sender's older transit that failed ended its newer one")
	}

	// A push of a transit's entry that this member writes but cannot index
	// is not acknowledged, and keeps the transit: the bytes are durable, so
	// the sender's retry within the transit indexes them and is
	// acknowledged (ADR 0148 decision 4).
	entryBody := []byte("an entry of the sender's manifest")
	entry := materialTestDigest(entryBody)
	f.receiver.Holders().RecordTransit(f.seedKey, materialTestDigest([]byte("the sender's manifest")),
		materialManifest{Files: []materialManifestFile{{Class: MaterialAgentOverride, SHA256: entry}}}, time.Now())
	// The cluster leaves the serving phase while the bytes arrive, after
	// the push was admitted: the index row cannot be written.
	freeze := &firstReadHook{r: bytes.NewReader(entryBody), hook: func() {
		if err := f.st.DB().Exec("UPDATE maintenance_phase SET phase='freezing',revision=revision+1").Error; err != nil {
			t.Error(err)
		}
	}}
	unindexed := holderRouteRequest(f.seed, http.MethodPost, materialReplicaPath+"/"+entry, nil)
	unindexed.Body = io.NopCloser(freeze)
	unindexed.ContentLength = int64(len(entryBody))
	unindexed.Header.Set("Content-Type", "application/octet-stream")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, unindexed)
	if !freeze.hooked || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a push this member could not index: HTTP %d %q (body read: %v), want 503", w.Code, w.Body, freeze.hooked)
	}
	if !f.receiver.Holders().TransitFrom(f.seedKey, entry, time.Now()) {
		t.Fatal("a push this member could not index ended its transit")
	}
	if err := f.st.DB().Exec("UPDATE maintenance_phase SET phase='serving',revision=revision+1").Error; err != nil {
		t.Fatal(err)
	}
	retry := holderRouteRequest(f.seed, http.MethodPost, materialReplicaPath+"/"+entry, entryBody)
	retry.ContentLength = int64(len(entryBody))
	retry.Header.Set("Content-Type", "application/octet-stream")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, retry)
	if w.Code != http.StatusCreated {
		t.Fatalf("the sender's retry of the push this member could not index: HTTP %d %q, want 201", w.Code, w.Body)
	}
	rows, err := f.st.MaterialReplicasByDigests(t.Context(), int64(f.receiver.MemberID()), []string{entry})
	if err != nil || len(rows) != 1 {
		t.Fatalf("the retry's index row: %+v, %v; want one", rows, err)
	}
}
