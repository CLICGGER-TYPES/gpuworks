//go:build linux && dqlite

package app

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestClusterBaselineAndReplacementDTOWireJSON(t *testing.T) {
	req := dto.ClusterReplacementRequest{OwnID: "18446744073709551615"}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal replacement req: %v", err)
	}
	if string(raw) != `{"own_id":"18446744073709551615"}` {
		t.Fatalf("replacement req wire JSON=%s", raw)
	}

	resp := dto.ClusterReplacementResponse{
		Stage:                  "completed",
		ReplacesKeyFingerprint: strings.Repeat("a", 64),
		TargetMemberID:         "9223372036854775809",
		Completed:              true,
	}
	raw, err = json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal replacement resp: %v", err)
	}
	wantResp := `{"stage":"completed","replaces_key_fingerprint":"` + strings.Repeat("a", 64) + `","target_member_id":"9223372036854775809","completed":true}`
	if string(raw) != wantResp {
		t.Fatalf("replacement resp wire JSON=%s, want %s", raw, wantResp)
	}

	bResp := dto.ClusterBaselineResponse{
		ReadPoint: "abc123",
		Items: []dto.ClusterBaselineItem{
			{Class: baselineManifestClass, Key: strings.Repeat("1", 64), ConsumerPath: "material-replicas/11/" + strings.Repeat("1", 64), Size: 256},
		},
		NextCursor:             "material-replicas/11/" + strings.Repeat("1", 64),
		TotalBytes:             256,
		WindowRemainingSeconds: 600,
	}
	raw, err = json.Marshal(bResp)
	if err != nil {
		t.Fatalf("marshal baseline resp: %v", err)
	}
	if !strings.Contains(string(raw), `"read_point":"abc123"`) || !strings.Contains(string(raw), `"window_remaining_seconds":600`) {
		t.Fatalf("baseline resp wire JSON=%s", raw)
	}
}

func TestBaselineSessionStorePaginationLimitsEvictionAndExpiry(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	// Pre-populate stale file to verify startup cleans baseline-exports/.
	staleDir := filepath.Join(dir, baselineExportDirName)
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(staleDir, "stale.jsonl")
	if err := os.WriteFile(staleFile, []byte("stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newBaselineSessionStore(dir)
	if _, err := os.Stat(staleFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected startup to remove stale baseline export file, stat err=%v", err)
	}
	s.now = func() time.Time { return now }
	s.pageSize = 2

	items := []dto.ClusterBaselineItem{
		{Class: baselineManifestClass, Key: strings.Repeat("1", 64), ConsumerPath: "a/1", Size: 10},
		{Class: string(memberdata.ClassSSHHostKeys), Key: strings.Repeat("2", 64), ConsumerPath: "b/2", Size: 20},
		{Class: string(memberdata.ClassBatchFile), Key: strings.Repeat("3", 64), ConsumerPath: "c/3", Size: 30},
	}

	keyA := strings.Repeat("a", 64)
	sess, err := s.create(keyA, items)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if sess.totalBytes != 60 || sess.itemCount != 3 {
		t.Fatalf("unexpected session totals: %+v", sess)
	}

	// Page 1 returns first 2 items with nextCursor="b/2".
	page1, next1, err := s.readPage(sess, "")
	if err != nil || len(page1) != 2 || next1 != "b/2" {
		t.Fatalf("page1 len=%d next=%q err=%v", len(page1), next1, err)
	}
	// Page 2 resumes after "b/2" and returns remaining 1 item with empty nextCursor.
	page2, next2, err := s.readPage(sess, next1)
	if err != nil || len(page2) != 1 || page2[0].ConsumerPath != "c/3" || next2 != "" {
		t.Fatalf("page2=%+v next=%q err=%v", page2, next2, err)
	}

	// Stale cursor (not present in session file) must return errBaselineCursorNotFound,
	// not an empty page.
	if _, _, err := s.readPage(sess, "nonexistent/cursor"); !errors.Is(err, errBaselineCursorNotFound) {
		t.Fatalf("stale cursor: got err=%v, want errBaselineCursorNotFound", err)
	}

	// Concurrent read protection: pinning sess prevents LRU eviction and idle
	// sweep from unlinking its backing file while a reader is in flight.
	unpinA := s.pin(sess)
	s.maxFileBytes = 4096
	s.maxTotalBytes = sess.fileBytes + 10
	now = now.Add(time.Minute)
	if _, err := s.create(strings.Repeat("d", 64), items); err != nil {
		t.Fatalf("create keyD while keyA pinned: %v", err)
	}
	if _, err := os.Stat(sess.filePath); err != nil {
		t.Fatalf("pinned session file must not be unlinked by LRU eviction: %v", err)
	}
	unpinA()
	s.mu.Lock()
	s.deleteLocked(strings.Repeat("d", 64), s.sessions[strings.Repeat("d", 64)])
	s.mu.Unlock()

	// Same key re-requesting page 1 gets the same read_point while alive.
	if got := s.get(keyA); got == nil || got.readPoint != sess.readPoint {
		t.Fatalf("expected same session read_point %q, got %+v", sess.readPoint, got)
	}

	// Concurrency limits: max 1 per key, max 2 per member.
	relA, ok := s.acquire(keyA)
	if !ok {
		t.Fatal("acquire keyA 1st should succeed")
	}
	if _, ok := s.acquire(keyA); ok {
		t.Fatal("acquire keyA 2nd must be rejected (max 1 per key)")
	}
	keyB := strings.Repeat("b", 64)
	keyC := strings.Repeat("c", 64)
	relB, ok := s.acquire(keyB)
	if !ok {
		t.Fatal("acquire keyB should succeed (total=2)")
	}
	if _, ok := s.acquire(keyC); ok {
		t.Fatal("acquire keyC must be rejected (max 2 per member)")
	}
	relA()
	relB()

	// 512 MiB cap (simulated with small cap) returns baselineTooLargeError.
	s.maxFileBytes = 50
	if _, err := s.create(keyB, items); err == nil {
		t.Fatal("expected baselineTooLargeError")
	} else {
		var tooLarge *baselineTooLargeError
		if !errors.As(err, &tooLarge) || tooLarge.capBytes != 50 {
			t.Fatalf("expected baselineTooLargeError(cap=50), got %v", err)
		}
	}

	// Total size cap triggers LRU eviction of oldest session.
	s.maxFileBytes = 4096
	s.maxTotalBytes = sess.fileBytes + 10 // Room for only 1 session.
	now = now.Add(time.Minute)
	sessB, err := s.create(keyB, items)
	if err != nil {
		t.Fatalf("create keyB session: %v", err)
	}
	if s.get(keyA) != nil {
		t.Fatal("expected oldest session keyA to be LRU-evicted")
	}
	if _, err := os.Stat(sess.filePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected evicted session file to be removed, stat err=%v", err)
	}
	if s.get(keyB) == nil || s.get(keyB).readPoint != sessB.readPoint {
		t.Fatal("expected keyB session to remain active")
	}

	// Idle TTL expiry after 10 minutes removes session and its file.
	now = now.Add(11 * time.Minute)
	if s.get(keyB) != nil {
		t.Fatal("expected keyB session to expire after 10 minutes idle")
	}
	if _, err := os.Stat(sessB.filePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected expired session file to be removed, stat err=%v", err)
	}
}

func TestHandleClusterBaselineClosureAndMissingTLS(t *testing.T) {
	// Closure refusal (e.g. CLUSTER_DATA_SUPERSEDED) rejects before TLS/DB.
	req := httptest.NewRequest(http.MethodPost, "/_cluster/baseline", nil)
	rec := httptest.NewRecorder()
	handleClusterBaseline(rec, req, nil, nil, nil, nil, func() *messages.Refusal {
		return messages.Persistent(messages.ErrorClusterDataSuperseded, nil, "member data superseded")
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closure status=%d, want 503 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), messages.ErrorClusterDataSuperseded) {
		t.Fatalf("closure body=%s, want %s", rec.Body.String(), messages.ErrorClusterDataSuperseded)
	}

	// Missing TLS peer certificate returns 403 MATERIAL_READ_FORBIDDEN.
	req2 := httptest.NewRequest(http.MethodPost, "/_cluster/baseline", nil)
	rec2 := httptest.NewRecorder()
	handleClusterBaseline(rec2, req2, nil, nil, nil, nil, nil)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("no-TLS status=%d, want 403 (body=%s)", rec2.Code, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), messages.ErrorMaterialReadForbidden) {
		t.Fatalf("no-TLS body=%s, want %s", rec2.Body.String(), messages.ErrorMaterialReadForbidden)
	}
}

func TestFetchBaselineZeroWindowSetsDeadlineAndENOSPCSurfacesDirectly(t *testing.T) {
	clusterID := strings.Repeat("6", 32)
	now := time.Now().UTC()
	caCert, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	caFP, err := identity.CertificateFingerprint(caCert)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := identity.LoadAuthority(caCert, caKey, clusterID, caFP, now)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_ = os.Chmod(dir, 0o700)
	srvKey, err := identity.CreateMemberKey(filepath.Join(dir, "srv.key"))
	if err != nil {
		t.Fatal(err)
	}
	srvCSR, err := identity.NewMemberCSR(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	srvFP, err := identity.CSRKeyFingerprint(srvCSR)
	if err != nil {
		t.Fatal(err)
	}
	srvCert, err := auth.IssueMemberCertificate(srvCSR, srvFP, "127.0.0.1:9001", "127.0.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	srvChain := append(append([]byte(nil), srvCert...), caCert...)
	srvPair, err := tls.X509KeyPair(srvChain, srvKey)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := identity.CreateMemberKey(filepath.Join(dir, "client.key"))
	if err != nil {
		t.Fatal(err)
	}
	clientCSR, err := identity.NewMemberCSR(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	clientFP, err := identity.CSRKeyFingerprint(clientCSR)
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := auth.IssueMemberCertificate(clientCSR, clientFP, "127.0.0.1:9002", "", now)
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("baseline-payload-bytes")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case enrollment.BaselinePath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(dto.ClusterBaselineResponse{
				ReadPoint:              "rp-zero",
				Items:                  nil,
				WindowRemainingSeconds: 0,
			})
		case materialReplicaPath + "/" + digest:
			w.Header().Set("X-Gpuworks-Material-Member", "1")
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{srvPair},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// 1. WindowRemainingSeconds == 0 MUST set a non-zero windowDeadline so the
	// <60s pre-Raft guard triggers instead of being bypassed.
	client, err := enrollment.NewClient(srv.URL+"/api/v1/cluster/enrollment/certificate", clusterID, caFP, proto.ClusterProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	_, _, deadline, err := fetchBaselineFromEndpoint(t.Context(), client, clientCert, clientKey)
	if err != nil {
		t.Fatalf("fetchBaselineFromEndpoint: %v", err)
	}
	if deadline.IsZero() {
		t.Fatal("expected non-zero windowDeadline when WindowRemainingSeconds == 0")
	}
	if time.Until(deadline) >= joinBaselineMinWindowBeforeRaft {
		t.Fatalf("expected deadline < 60s when WindowRemainingSeconds == 0, got %v", time.Until(deadline))
	}

	// 2. ENOSPC during receiver.receive must propagate directly as syscall.ENOSPC
	// (never swallowed into *materialNotHeldError).
	replicasRoot := filepath.Join(dir, "material-replicas")
	if err := os.MkdirAll(replicasRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newPreJoinMaterialReceiver(replicasRoot)
	if err != nil {
		t.Fatal(err)
	}
	receiver.SetSyncFile(func(*os.File) error { return syscall.ENOSPC })

	trust, err := identity.NewTrust(caCert, clusterID, caFP, now)
	if err != nil {
		t.Fatal(err)
	}
	memberCert, err := identity.NewMemberCertificate(trust, clientCert, clientKey, now, identity.MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bundle := &enrollmentBundle{
		dataDir: dir,
		info: EnrollmentInfo{
			ClusterID:     clusterID,
			CAFingerprint: caFP,
			Protocol:      proto.ClusterProtocolVersion,
		},
		trust:  trust,
		member: memberCert,
	}
	members := []store.ClusterTransportMember{{
		ID:               1,
		Address:          "127.0.0.1:9001",
		Role:             "voter",
		KeyFingerprint:   srvFP,
		EnrollmentOrigin: srv.URL,
	}}
	item := dto.ClusterBaselineItem{
		Class:        string(memberdata.ClassBatchFile),
		Key:          digest,
		ConsumerPath: "batch-files/file-enospc",
		Size:         int64(len(payload)),
	}
	_, fetchErr := fetchOneBaselineItem(t.Context(), dir, bundle, receiver, 0, members, item)
	if !errors.Is(fetchErr, syscall.ENOSPC) {
		t.Fatalf("fetchOneBaselineItem ENOSPC: got %v, want syscall.ENOSPC", fetchErr)
	}

	// 3. Path traversal in ConsumerPath must never be accepted by alreadyPresentBaselineItem.
	badItem := dto.ClusterBaselineItem{
		Class:        string(memberdata.ClassBatchFile),
		Key:          digest,
		ConsumerPath: "../escape",
		Size:         int64(len(payload)),
	}
	if alreadyPresentBaselineItem(t.Context(), dir, replicasRoot, badItem) {
		t.Fatal("alreadyPresentBaselineItem must reject .. traversal")
	}

	// 4. HTTP 429 from /_cluster/baseline must trigger retry in fetchAllBaselinePages
	// instead of aborting immediately.
	origRetryDelay := baselineFetchRetryDelay
	baselineFetchRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { baselineFetchRetryDelay = origRetryDelay })

	var baselineCalls atomic.Int32
	srv429 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != enrollment.BaselinePath {
			http.NotFound(w, r)
			return
		}
		if baselineCalls.Add(1) <= 2 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("too many in-flight baseline requests"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(dto.ClusterBaselineResponse{
			ReadPoint:              "rp-after-429",
			Items:                  nil,
			WindowRemainingSeconds: 300,
		})
	}))
	srv429.TLS = srv.TLS
	srv429.StartTLS()
	t.Cleanup(srv429.Close)

	hold429 := &clusterJoinHold{
		info: ClusterJoinInfo{
			ClusterJoinTarget: ClusterJoinTarget{
				ClusterID:     clusterID,
				CAFingerprint: caFP,
				Protocol:      proto.ClusterProtocolVersion,
				EnrollmentURL: srv429.URL + "/api/v1/cluster/enrollment/certificate",
			},
		},
		key: clientKey,
		snapshot: joinMaterialSnapshot{
			CertificatePEM: string(clientCert),
		},
	}
	_, _, dl429, err := fetchAllBaselinePages(t.Context(), hold429, nil)
	if err != nil {
		t.Fatalf("fetchAllBaselinePages should retry 429 and succeed: %v", err)
	}
	if baselineCalls.Load() != 3 || dl429.IsZero() {
		t.Fatalf("expected 3 attempts (2x429 + 1x200) and non-zero deadline, got calls=%d deadline=%v", baselineCalls.Load(), dl429)
	}
}
