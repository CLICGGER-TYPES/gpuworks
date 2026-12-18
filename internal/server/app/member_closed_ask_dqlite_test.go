//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type closedTestModule struct {
	name     string
	answerFn func(ctx context.Context, cfg Config, question []byte) ([]byte, error)
	streamFn func(ctx context.Context, cfg Config, question []byte, w http.ResponseWriter) error
}

func (m *closedTestModule) Name() string { return m.name }

func (m *closedTestModule) AnswerClosedMember(ctx context.Context, cfg Config, question []byte) ([]byte, error) {
	if m.answerFn != nil {
		return m.answerFn(ctx, cfg, question)
	}
	return append([]byte("ok:"+filepath.Base(cfg.DataDir)+":"), question...), nil
}

func (m *closedTestModule) StreamClosedMember(ctx context.Context, cfg Config, question []byte, w http.ResponseWriter) error {
	if m.streamFn != nil {
		return m.streamFn(ctx, cfg, question, w)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, err := w.Write(append([]byte("stream:"), question...))
	return err
}

type plainTestModule struct{ name string }

func (m plainTestModule) Name() string { return m.name }

func closedExtensionTestMember(t *testing.T, f *closedFactsTLSFixture, mods []Module, allowed, revoked []string) (*enrollmentServer, string) {
	t.Helper()
	data := writeStatusRaft(t, statusIdentity(7, "127.0.0.1:9910", 0), fixtureMembers(), map[string]string{"dqlite-lock": ""})
	writeMemberIdentity(t, f, data, closedStatusPort(t), f.serverPair)
	f.bundle.dataDir = data
	local := Config{
		DataDir:    data,
		DBPath:     filepath.Join(data, "gpuworks.db"),
		Extensions: Extensions{Modules: mods},
	}
	allowedCopy := append([]string(nil), allowed...)
	revokedCopy := append([]string(nil), revoked...)
	sort.Strings(allowedCopy)
	sort.Strings(revokedCopy)
	policy := identity.TransportPolicy{
		ClusterID:     f.bundle.info.ClusterID,
		CAFingerprint: f.bundle.info.CAFingerprint,
		Revision:      1,
		AllowedKeys:   allowedCopy,
		RevokedKeys:   revokedCopy,
	}
	path, _, err := ClusterTransportPolicyPath(local)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := identity.PublishTransportPolicy(path, 0, policy); err != nil {
		t.Fatal(err)
	}
	session := &upgradeStepSession{admitted: f.requesterKey}
	server, err := newClosedFactsEnrollmentServer(f.bundle, session, local, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Close(ctx)
	})
	return server, data
}

func TestClosedMemberExtensionRoutesStayWithObservationGate(t *testing.T) {
	for _, path := range []string{
		"/_cluster/x/sample",
		"/_cluster/x/sample/stream",
		"/_cluster/x/",
	} {
		if !listenerObservationPath(path) {
			t.Fatalf("listenerObservationPath(%q) = false, want true", path)
		}
	}
	if listenerObservationPath("/_cluster/other") {
		t.Fatal("listenerObservationPath(/_cluster/other) = true, want false")
	}

	baseHit := false
	preparedHit := false
	gate := newEnrollmentHandlerGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		baseHit = true
		w.WriteHeader(http.StatusOK)
	}))
	gate.install(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		preparedHit = true
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_cluster/x/sample", nil))
	if !baseHit || preparedHit || rec.Code != http.StatusOK {
		t.Fatalf("gate routed /_cluster/x/sample to base=%v prepared=%v code=%d", baseHit, preparedHit, rec.Code)
	}
}

func TestClosedMemberAskAndStreamAuthAndBounds(t *testing.T) {
	f := newClosedFactsTLSFixture(t)
	mod := &closedTestModule{name: "sample"}
	server, serverData := closedExtensionTestMember(
		t, f,
		[]Module{mod, plainTestModule{name: "plain"}},
		[]string{f.serverKey, f.requesterKey},
		[]string{f.otherKey},
	)
	origin := "https://" + server.Addr()

	admittedDir := t.TempDir()
	writeMemberIdentity(t, f, admittedDir, closedStatusPort(t), f.requesterPair)
	admittedCfg := Config{DataDir: admittedDir}

	revokedDir := t.TempDir()
	writeMemberIdentity(t, f, revokedDir, closedStatusPort(t), f.otherPair)
	revokedCfg := Config{DataDir: revokedDir}

	// Admitted member succeeds on ask, stream, and upgrade step.
	reply, err := AskClosedMember(t.Context(), admittedCfg, origin, f.serverKey, "sample", []byte("ping"))
	wantReply := "ok:" + filepath.Base(serverData) + ":ping"
	if err != nil || string(reply) != wantReply {
		t.Fatalf("AskClosedMember = %q, %v; want %q", reply, err, wantReply)
	}

	var streamed bytes.Buffer
	if err := StreamClosedMember(t.Context(), admittedCfg, origin, f.serverKey, "sample", []byte("pull"), &streamed); err != nil || streamed.String() != "stream:pull" {
		t.Fatalf("StreamClosedMember = %q, %v; want stream:pull", streamed.String(), err)
	}

	step, err := ClusterUpgradeStepOnPeer(t.Context(), admittedCfg, origin, f.serverKey, enrollment.ClusterUpgradeStatus, 5*time.Second)
	if err != nil || step.Action != enrollment.ClusterUpgradeStatus {
		t.Fatalf("ClusterUpgradeStepOnPeer = %+v, %v", step, err)
	}

	// Revoked member gets 403 on both ask and stream.
	var statusErr *enrollment.StatusError
	if _, err := AskClosedMember(t.Context(), revokedCfg, origin, f.serverKey, "sample", []byte("ping")); !errors.As(err, &statusErr) || statusErr.Code != http.StatusForbidden {
		t.Fatalf("revoked AskClosedMember = %v, want 403", err)
	}
	if err := StreamClosedMember(t.Context(), revokedCfg, origin, f.serverKey, "sample", []byte("pull"), io.Discard); !errors.As(err, &statusErr) || statusErr.Code != http.StatusForbidden {
		t.Fatalf("revoked StreamClosedMember = %v, want 403", err)
	}

	// Un-admitted member (valid CA cert, absent from policy) gets 403.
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
	unadmittedCertPEM, err := f.bundle.issuer.IssueMember(unadmittedCSR, unadmittedFP, "127.0.0.1:9920", time.Now().UTC(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	unadmittedPair, err := tls.X509KeyPair(unadmittedCertPEM, unadmittedKey)
	if err != nil {
		t.Fatal(err)
	}
	unadmittedDir := t.TempDir()
	writeMemberIdentity(t, f, unadmittedDir, closedStatusPort(t), unadmittedPair)
	if _, err := AskClosedMember(t.Context(), Config{DataDir: unadmittedDir}, origin, f.serverKey, "sample", []byte("ping")); !errors.As(err, &statusErr) || statusErr.Code != http.StatusForbidden {
		t.Fatalf("unadmitted AskClosedMember = %v, want 403", err)
	}

	// Wrong CA fails TLS verification.
	otherCA := newClosedFactsTLSFixture(t)
	otherCADir := t.TempDir()
	writeMemberIdentity(t, otherCA, otherCADir, closedStatusPort(t), otherCA.requesterPair)
	if _, err := AskClosedMember(t.Context(), Config{DataDir: otherCADir}, origin, f.serverKey, "sample", []byte("ping")); err == nil || errors.As(err, &statusErr) {
		t.Fatalf("wrong CA AskClosedMember = %v, want TLS error", err)
	}

	// Wrong peer key pin fails TLS verification.
	if _, err := AskClosedMember(t.Context(), admittedCfg, origin, f.otherKey, "sample", []byte("ping")); err == nil || errors.As(err, &statusErr) {
		t.Fatalf("wrong peer key pin AskClosedMember = %v, want TLS error", err)
	}
	if _, err := AskClosedMember(t.Context(), admittedCfg, origin, "", "sample", []byte("ping")); err == nil {
		t.Fatal("empty peer key pin was accepted")
	}

	// Unknown or non-implementing modules get 404.
	for _, target := range []string{"unknown", "plain"} {
		if _, err := AskClosedMember(t.Context(), admittedCfg, origin, f.serverKey, target, []byte("ping")); !errors.As(err, &statusErr) || statusErr.Code != http.StatusNotFound {
			t.Fatalf("AskClosedMember(%q) = %v, want 404", target, err)
		}
		if err := StreamClosedMember(t.Context(), admittedCfg, origin, f.serverKey, target, []byte("pull"), io.Discard); !errors.As(err, &statusErr) || statusErr.Code != http.StatusNotFound {
			t.Fatalf("StreamClosedMember(%q) = %v, want 404", target, err)
		}
	}

	// Oversized request is rejected client-side and gets 413 server-side.
	oversized := bytes.Repeat([]byte("x"), MemberQuestionLimit+1)
	if _, err := AskClosedMember(t.Context(), admittedCfg, origin, f.serverKey, "sample", oversized); err == nil {
		t.Fatal("oversized AskClosedMember was accepted locally")
	}
	rawClient, err := enrollment.NewClient(origin+enrollmentCertificatePath, f.bundle.info.ClusterID, f.bundle.info.CAFingerprint, store.ClusterProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer rawClient.Close()
	cert, key := memberPEM(t, f.requesterPair)
	if _, err := rawClient.AskClusterExtension(t.Context(), cert, key, "sample", oversized, MemberQuestionLimit, f.serverKey); !errors.As(err, &statusErr) || statusErr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("raw oversized AskClusterExtension = %v, want 413", err)
	}
	if _, err := rawClient.OpenClusterExtensionStream(t.Context(), cert, key, "sample", oversized, f.serverKey); !errors.As(err, &statusErr) || statusErr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("raw oversized OpenClusterExtensionStream = %v, want 413", err)
	}

	// Oversized answer returns 503.
	mod.answerFn = func(context.Context, Config, []byte) ([]byte, error) {
		return bytes.Repeat([]byte("a"), MemberQuestionLimit+1), nil
	}
	if _, err := AskClosedMember(t.Context(), admittedCfg, origin, f.serverKey, "sample", []byte("big")); !errors.As(err, &statusErr) || statusErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("oversized answer = %v, want 503", err)
	}

	// Mid-stream error after headers aborts the stream rather than returning clean EOF.
	mod.streamFn = func(_ context.Context, _ Config, _ []byte, w http.ResponseWriter) error {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		_ = http.NewResponseController(w).Flush()
		return errors.New("disk read failed")
	}
	if err := StreamClosedMember(t.Context(), admittedCfg, origin, f.serverKey, "sample", []byte("broken"), io.Discard); err == nil {
		t.Fatal("mid-stream failure returned nil error")
	}

	// Non-POST method returns 405; traversal path returns 404.
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(f.bundle.ca)
	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{f.requesterPair}},
		},
	}
	defer httpClient.CloseIdleConnections()
	getResp, err := httpClient.Get(origin + "/_cluster/x/sample")
	if err != nil {
		t.Fatal(err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed || getResp.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET /_cluster/x/sample = %d Allow=%q, want 405 POST", getResp.StatusCode, getResp.Header.Get("Allow"))
	}
	travResp, err := httpClient.Post(origin+"/_cluster/x/sample/extra", "application/octet-stream", strings.NewReader("hi"))
	if err != nil {
		t.Fatal(err)
	}
	_ = travResp.Body.Close()
	if travResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /_cluster/x/sample/extra = %d, want 404", travResp.StatusCode)
	}
	encReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/_cluster/x/sample%2Fstream", strings.NewReader("hi"))
	if err != nil {
		t.Fatal(err)
	}
	encResp, err := httpClient.Do(encReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = encResp.Body.Close()
	if encResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /_cluster/x/sample%%2Fstream = %d, want 404", encResp.StatusCode)
	}
}

func TestClosedMemberStreamSingleConcurrencySlotAndWriteDeadline(t *testing.T) {
	previousWriteTimeout := enrollmentWriteTimeout
	enrollmentWriteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { enrollmentWriteTimeout = previousWriteTimeout })

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	f := newClosedFactsTLSFixture(t)
	mod := &closedTestModule{
		name: "slow",
		streamFn: func(_ context.Context, _ Config, _ []byte, w http.ResponseWriter) error {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			_, err := w.Write([]byte("completed-after-write-timeout"))
			return err
		},
	}
	server, _ := closedExtensionTestMember(t, f, []Module{mod}, []string{f.serverKey, f.requesterKey}, nil)
	origin := "https://" + server.Addr()

	callerDir := t.TempDir()
	writeMemberIdentity(t, f, callerDir, closedStatusPort(t), f.requesterPair)
	callerCfg := Config{DataDir: callerDir}

	var firstBuf bytes.Buffer
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- StreamClosedMember(t.Context(), callerCfg, origin, f.serverKey, "slow", []byte("one"), &firstBuf)
	}()

	<-entered

	// Second concurrent stream gets 429 immediately with Retry-After: 5.
	var statusErr *enrollment.StatusError
	if err := StreamClosedMember(t.Context(), callerCfg, origin, f.serverKey, "slow", []byte("two"), io.Discard); !errors.As(err, &statusErr) || statusErr.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrent stream = %v, want 429", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(f.bundle.ca)
	busyClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{f.requesterPair}},
		},
	}
	defer busyClient.CloseIdleConnections()
	busyResp, err := busyClient.Post(origin+"/_cluster/x/slow/stream", "application/octet-stream", strings.NewReader("two"))
	if err != nil {
		t.Fatal(err)
	}
	_ = busyResp.Body.Close()
	if busyResp.StatusCode != http.StatusTooManyRequests || busyResp.Header.Get("Retry-After") != "5" {
		t.Fatalf("concurrent raw stream = %d Retry-After=%q, want 429 5", busyResp.StatusCode, busyResp.Header.Get("Retry-After"))
	}

	// Wait past the listener's own write timeout before finishing first stream.
	time.Sleep(500 * time.Millisecond)
	close(release)
	if err := <-firstDone; err != nil || firstBuf.String() != "completed-after-write-timeout" {
		t.Fatalf("first stream = %q, %v; want full payload past write timeout", firstBuf.String(), err)
	}

	// Slot is released for subsequent streams.
	var nextBuf bytes.Buffer
	if err := StreamClosedMember(t.Context(), callerCfg, origin, f.serverKey, "slow", []byte("three"), &nextBuf); err != nil || nextBuf.String() != "completed-after-write-timeout" {
		t.Fatalf("subsequent stream = %q, %v", nextBuf.String(), err)
	}
}

func TestClosedMemberStreamPreHeaderTimeoutReturns503(t *testing.T) {
	prevTimeout := closedMemberStreamTimeout
	closedMemberStreamTimeout = 150 * time.Millisecond
	t.Cleanup(func() { closedMemberStreamTimeout = prevTimeout })

	f := newClosedFactsTLSFixture(t)
	mod := &closedTestModule{
		name: "hang",
		streamFn: func(ctx context.Context, _ Config, _ []byte, _ http.ResponseWriter) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	server, _ := closedExtensionTestMember(t, f, []Module{mod}, []string{f.serverKey, f.requesterKey}, nil)
	callerDir := t.TempDir()
	writeMemberIdentity(t, f, callerDir, closedStatusPort(t), f.requesterPair)

	var statusErr *enrollment.StatusError
	err := StreamClosedMember(t.Context(), Config{DataDir: callerDir}, "https://"+server.Addr(), f.serverKey, "hang", []byte("wait"), io.Discard)
	if !errors.As(err, &statusErr) || statusErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("pre-header stream timeout = %v, want 503", err)
	}
}

func TestDiscoverClusterPeersLivePruningAndFallbackWithoutLeader(t *testing.T) {
	f := newClosedFactsTLSFixture(t)
	data := writeStatusRaft(t, statusIdentity(9, "127.0.0.1:9911", 0), fixtureMembers(), map[string]string{"dqlite-lock": ""})
	listen := "127.0.0.1:19443"
	writeMemberIdentity(t, f, data, listen, f.requesterPair)
	cfg := Config{DataDir: data}

	prev := clusterPeerDiscoveryFetch
	t.Cleanup(func() { clusterPeerDiscoveryFetch = prev })

	// Fallback when no DB leader / discovery is reachable.
	clusterPeerDiscoveryFetch = func(context.Context, Config, clusterStatus, string, string, time.Duration) ([]enrollment.ClusterMember, bool) {
		return nil, false
	}
	peers, err := DiscoverClusterPeers(t.Context(), cfg, 2*time.Second)
	if err != nil {
		t.Fatalf("fallback DiscoverClusterPeers: %v", err)
	}
	if len(peers) != 3 {
		t.Fatalf("fallback peers = %+v, want 3", peers)
	}
	if peers[0].ID != 7 || peers[0].Self || peers[0].EnrollmentOrigin != "https://127.0.0.1:19443" {
		t.Fatalf("peer 0 = %+v", peers[0])
	}
	if peers[1].ID != 9 || !peers[1].Self || peers[1].EnrollmentOrigin != "https://"+listen || peers[1].KeyFingerprint != f.requesterKey {
		t.Fatalf("self peer = %+v, want key %s", peers[1], f.requesterKey)
	}

	// Live discovery replaces cached membership, pruning removed member 11 and adding member 13.
	clusterPeerDiscoveryFetch = func(context.Context, Config, clusterStatus, string, string, time.Duration) ([]enrollment.ClusterMember, bool) {
		return []enrollment.ClusterMember{
			{ID: 7, Address: "127.0.0.1:9910", Role: "voter", EnrollmentOrigin: "https://127.0.0.1:29443", KeyFingerprint: f.serverKey},
			{ID: 9, Address: "127.0.0.1:9911", Role: "voter", EnrollmentOrigin: "https://" + listen, KeyFingerprint: f.requesterKey},
			{ID: 13, Address: "127.0.0.1:9913", Role: "voter", EnrollmentOrigin: "https://127.0.0.1:39443", KeyFingerprint: f.otherKey},
		}, true
	}
	live, err := DiscoverClusterPeers(t.Context(), cfg, 2*time.Second)
	if err != nil {
		t.Fatalf("live DiscoverClusterPeers: %v", err)
	}
	if len(live) != 3 || live[0].ID != 7 || live[1].ID != 9 || live[2].ID != 13 ||
		live[0].KeyFingerprint != f.serverKey || live[0].EnrollmentOrigin != "https://127.0.0.1:29443" ||
		live[2].KeyFingerprint != f.otherKey || live[2].EnrollmentOrigin != "https://127.0.0.1:39443" {
		t.Fatalf("live peers = %+v, want IDs [7,9,13] with member 11 pruned", live)
	}
}

func TestDiscoverClusterPeersStoppedSelfUsesPeerQuorumDiscovery(t *testing.T) {
	f, session := newClosedDiscoveryRouteFixture(t)
	peerServer, err := newClosedFactsEnrollmentServer(f.bundle, session, Config{}, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := peerServer.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = peerServer.Close(ctx)
	})
	peerOrigin := "https://" + peerServer.Addr()

	// Self (member 9) has a stopped local enrollment listener, a persisted
	// transport_policy.json, and join config pointing to the live peer.
	data := writeStatusRaft(t, statusIdentity(9, "127.0.0.1:9911", 0), fixtureMembers(), map[string]string{"dqlite-lock": ""})
	writeMemberIdentity(t, f, data, closedStatusPort(t), f.requesterPair)
	selfCfg := Config{DataDir: data, DBPath: filepath.Join(data, "gpuworks.db")}
	joinDir := selfCfg.DBPath + ".join"
	if err := os.MkdirAll(joinDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, requesterKeyPEM := memberPEM(t, f.requesterPair)
	if err := os.WriteFile(filepath.Join(joinDir, "member.key"), requesterKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	joinCfg := `{"cluster_id":"` + f.bundle.info.ClusterID + `","ca_fingerprint":"` + f.bundle.info.CAFingerprint + `","protocol":1,"address":"127.0.0.1:9911","key_fingerprint":"` + f.requesterKey + `","enrollment_url":"` + peerOrigin + enrollmentCertificatePath + `"}`
	if err := os.WriteFile(filepath.Join(joinDir, "config.json"), []byte(joinCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	allowed := []string{f.serverKey, f.requesterKey, f.otherKey}
	sort.Strings(allowed)
	policy := identity.TransportPolicy{
		ClusterID:     f.bundle.info.ClusterID,
		CAFingerprint: f.bundle.info.CAFingerprint,
		Revision:      1,
		AllowedKeys:   allowed,
		RevokedKeys:   []string{},
	}
	policyPath, _, err := ClusterTransportPolicyPath(selfCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(policyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := identity.PublishTransportPolicy(policyPath, 0, policy); err != nil {
		t.Fatal(err)
	}

	// Disable statusQuorumFetch so peer discovery must come from
	// FetchClusterQuorumDiscovery via local transport_policy.json.
	prevQuorum := statusQuorumFetch
	statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
		return enrollment.ClusterQuorumFacts{}, false
	}
	t.Cleanup(func() { statusQuorumFetch = prevQuorum })

	peers, err := DiscoverClusterPeers(t.Context(), selfCfg, 5*time.Second)
	if err != nil {
		t.Fatalf("DiscoverClusterPeers with stopped self: %v", err)
	}
	if len(peers) != 3 {
		t.Fatalf("peers = %+v, want 3", peers)
	}
	byID := map[uint64]ClusterPeerEndpoint{}
	for _, p := range peers {
		byID[p.ID] = p
	}
	if byID[7].KeyFingerprint != f.serverKey || byID[9].KeyFingerprint != f.requesterKey || !byID[9].Self || byID[11].KeyFingerprint != f.otherKey {
		t.Fatalf("stopped-self discovered peers = %+v, want real peer key fingerprints", peers)
	}
}
