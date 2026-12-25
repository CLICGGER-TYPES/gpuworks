//go:build linux && dqlite

package app

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestReconcileJoinRotationCrashStatesAndHasRaftRecords(t *testing.T) {
	t.Run("hasRaftRecords detects Raft artifacts only", func(t *testing.T) {
		raftDir := filepath.Join(t.TempDir(), "gpuworks.db.dqlite")
		has, err := hasRaftRecords(raftDir)
		if err != nil || has {
			t.Fatalf("absent raftDir: has=%v err=%v", has, err)
		}
		if err := os.MkdirAll(raftDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if has, err := hasRaftRecords(raftDir); err != nil || has {
			t.Fatalf("empty raftDir: has=%v err=%v", has, err)
		}
		// Only info.yaml triggers database_started.
		if err := os.WriteFile(filepath.Join(raftDir, "info.yaml"), []byte("ID: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if has, err := hasRaftRecords(raftDir); err != nil || !has {
			t.Fatalf("raftDir with info.yaml: has=%v err=%v", has, err)
		}
	})

	t.Run("state 2: no .join, has .join.old and .join.staging completes swap and updates maintenance", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "gpuworks.db")
		oldDir := dbPath + joinRotationSuffixOld
		stagingDir := dbPath + joinRotationSuffixStaging
		tempDir := filepath.Join(root, joinRotationTempPrefix+"leftover")
		for _, d := range []string{oldDir, stagingDir, tempDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		newInfo := ClusterJoinInfo{KeyFingerprint: strings.Repeat("b", 64)}
		raw, _ := json.Marshal(newInfo)
		if err := os.WriteFile(filepath.Join(stagingDir, "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath+".maintenance", []byte("cluster-join "+strings.Repeat("a", 64)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath+".maintenance.rotate-tmp", []byte("stale-tmp"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := reconcileJoinRotationCrashState(dbPath); err != nil {
			t.Fatalf("reconcileJoinRotationCrashState: %v", err)
		}
		if !dirOrFileExists(dbPath+".join") || dirOrFileExists(oldDir) || dirOrFileExists(stagingDir) || dirOrFileExists(tempDir) || dirOrFileExists(dbPath+".maintenance.rotate-tmp") {
			t.Fatalf("unexpected directory state after state-2 recovery")
		}
		marker, err := os.ReadFile(dbPath + ".maintenance")
		if err != nil || string(marker) != "cluster-join "+strings.Repeat("b", 64)+"\n" {
			t.Fatalf("maintenance marker=%q err=%v", string(marker), err)
		}
	})

	t.Run("state 3: has .join and .join.old without .join.staging cleans .old", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "gpuworks.db")
		joinDir := dbPath + ".join"
		oldDir := dbPath + joinRotationSuffixOld
		for _, d := range []string{joinDir, oldDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		info := ClusterJoinInfo{KeyFingerprint: strings.Repeat("c", 64)}
		raw, _ := json.Marshal(info)
		if err := os.WriteFile(filepath.Join(joinDir, "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := reconcileJoinRotationCrashState(dbPath); err != nil {
			t.Fatalf("reconcileJoinRotationCrashState: %v", err)
		}
		if !dirOrFileExists(joinDir) || dirOrFileExists(oldDir) {
			t.Fatalf("expected .join kept and .join.old removed")
		}
	})
}

func TestReceiveClusterMaterialsIdentityRotationFlowAndRefusals(t *testing.T) {
	origWin := joinRotationClockSkewWindow
	origInt := joinRotationRetryInterval
	joinRotationClockSkewWindow = 300 * time.Millisecond
	joinRotationRetryInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		joinRotationClockSkewWindow = origWin
		joinRotationRetryInterval = origInt
	})

	clusterID := strings.Repeat("3", 32)
	now := time.Now().UTC()
	caCert, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatalf("NewAuthority: %v", err)
	}
	caFP, err := identity.CertificateFingerprint(caCert)
	if err != nil {
		t.Fatalf("CertificateFingerprint: %v", err)
	}
	auth, err := identity.LoadAuthority(caCert, caKey, clusterID, caFP, now)
	if err != nil {
		t.Fatalf("LoadAuthority: %v", err)
	}
	srvDir := t.TempDir()
	_ = os.Chmod(srvDir, 0o700)
	serverKey, err := identity.CreateMemberKey(filepath.Join(srvDir, "srv.key"))
	if err != nil {
		t.Fatal(err)
	}
	serverCSR, err := identity.NewMemberCSR(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	serverFP, err := identity.CSRKeyFingerprint(serverCSR)
	if err != nil {
		t.Fatal(err)
	}
	serverCertPEM, err := auth.IssueMemberCertificate(serverCSR, serverFP, "127.0.0.1:9001", "127.0.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	chainPEM := append(append([]byte(nil), serverCertPEM...), caCert...)
	tlsCert, err := tls.X509KeyPair(chainPEM, serverKey)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	admitted := map[string]string{} // fp -> address
	revoked := map[string]bool{}
	validToken := "token-1"
	conflictOnce := 0

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/cluster/enrollment/certificate", func(w http.ResponseWriter, r *http.Request) {
		var req dto.ClusterCertificateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		fp, err := auth.CSRKeyFingerprint([]byte(req.CSRPEM))
		if err != nil {
			http.Error(w, "bad csr", 400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+validToken {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": api.ErrorClusterAdmissionRejected})
			return
		}
		if revoked[fp] {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": api.ErrorClusterAdmissionRejected})
			return
		}
		if conflictOnce > 0 {
			conflictOnce--
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": api.ErrorClusterAdmissionRejected})
			return
		}
		admitted[fp] = req.Address
		certPEM, err := auth.IssueMemberCertificate([]byte(req.CSRPEM), fp, req.Address, "", time.Now().UTC())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(dto.ClusterCertificateResponse{
			ClusterID:        clusterID,
			Protocol:         proto.ClusterProtocolVersion,
			KeyFingerprint:   fp,
			Address:          req.Address,
			CACertificatePEM: string(caCert),
			CertificatePEM:   string(certPEM),
		})
	})
	mux.HandleFunc("/api/v1/cluster/enrollment/certificate/recover", func(w http.ResponseWriter, r *http.Request) {
		var req dto.ClusterCertificateRecoveryRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		fp, err := auth.CSRKeyFingerprint([]byte(req.CSRPEM))
		if err != nil {
			http.Error(w, "bad csr", 400)
			return
		}
		mu.Lock()
		addr, ok := admitted[fp]
		isRev := revoked[fp]
		mu.Unlock()
		if !ok || isRev {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": api.ErrorClusterAdmissionRejected})
			return
		}
		certPEM, err := auth.IssueMemberCertificate([]byte(req.CSRPEM), fp, addr, "", time.Now().UTC())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(dto.ClusterCertificateResponse{
			ClusterID:        clusterID,
			Protocol:         proto.ClusterProtocolVersion,
			KeyFingerprint:   fp,
			Address:          addr,
			CACertificatePEM: string(caCert),
			CertificatePEM:   string(certPEM),
		})
	})
	mux.HandleFunc(enrollment.SecretsPath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(enrollment.BootstrapSecrets{
			ClusterID:        clusterID,
			Protocol:         proto.ClusterProtocolVersion,
			CACertificatePEM: string(caCert),
			CAKeyPEM:         string(caKey),
			MasterSecret:     []byte("0123456789abcdef0123456789abcdef"),
		})
	})
	mux.HandleFunc(enrollment.ClusterMembershipPath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(enrollment.ClusterMembershipSnapshot{
			ClusterID:      clusterID,
			CAFingerprint:  caFP,
			Protocol:       proto.ClusterProtocolVersion,
			SourceRevision: 1,
			Members: []enrollment.ClusterMember{{
				ID:             1,
				Address:        "127.0.0.1:9001",
				Role:           "voter",
				KeyFingerprint: serverFP,
			}},
		})
	})
	mux.HandleFunc(enrollment.BaselinePath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":   messages.ErrorMaterialReadForbidden,
			"params": map[string]any{"reason": "expired"},
		})
	})

	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		ClientAuth:   tls.RequestClientCert,
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	dataDir := t.TempDir()
	_ = os.Chmod(dataDir, 0o700)
	cfg := Config{DataDir: dataDir}
	target := ClusterJoinTarget{
		ClusterID:     clusterID,
		CAFingerprint: caFP,
		Protocol:      proto.ClusterProtocolVersion,
		EnrollmentURL: srv.URL + "/api/v1/cluster/enrollment/certificate",
		Address:       "127.0.0.1:9002",
	}

	// 1. Initial ReceiveClusterMaterials succeeds.
	first, err := ReceiveClusterMaterials(t.Context(), cfg, target, "token-1")
	if err != nil {
		t.Fatalf("first ReceiveClusterMaterials: %v", err)
	}
	// Plant a fetched baseline replica file to ensure rotation preserves it.
	replicaPath := filepath.Join(dataDir, "material-replicas", "aa", "kept")
	if err := os.MkdirAll(filepath.Dir(replicaPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replicaPath, []byte("baseline-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	assertRotationRefusal := func(t *testing.T, err error, wantReason string) {
		t.Helper()
		var pe *messages.ProductError
		if !errors.As(err, &pe) || pe.Code() != messages.ErrorClusterJoinIdentityRotationRefused {
			t.Fatalf("expected %s(%s), got %v", messages.ErrorClusterJoinIdentityRotationRefused, wantReason, err)
		}
		if pe.Params()["reason"] != wantReason {
			t.Fatalf("reason=%v, want %q", pe.Params()["reason"], wantReason)
		}
	}

	// 2. While first admission is still in use, calling with a token refuses previous_admission_in_use.
	_, err = ReceiveClusterMaterials(t.Context(), cfg, target, "token-2")
	assertRotationRefusal(t, err, "previous_admission_in_use")

	// 3. Different address refuses address_changed.
	diffTarget := target
	diffTarget.Address = "127.0.0.1:9009"
	_, err = ReceiveClusterMaterials(t.Context(), cfg, diffTarget, "token-2")
	assertRotationRefusal(t, err, "address_changed")

	// 4. Revoke first admission, then test database_started refusal when info.yaml exists.
	mu.Lock()
	revoked[first.KeyFingerprint] = true
	validToken = "token-2"
	conflictOnce = 2 // Simulate 2 clock-skew 403s before leader releases old admission!
	mu.Unlock()

	raftDir := filepath.Join(dataDir, "gpuworks.db.dqlite")
	if err := os.MkdirAll(raftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(raftDir, "info.yaml"), []byte("ID: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ReceiveClusterMaterials(t.Context(), cfg, target, "token-2")
	assertRotationRefusal(t, err, "database_started")
	if err := os.RemoveAll(raftDir); err != nil {
		t.Fatal(err)
	}

	// 5. Now rotation succeeds even after 2 clock-skew 403 retries, swaps identity, updates .maintenance, and keeps fetched files!
	rotated, err := ReceiveClusterMaterials(t.Context(), cfg, target, "token-2")
	if err != nil {
		t.Fatalf("ReceiveClusterMaterials rotation failed: %v", err)
	}
	if rotated.KeyFingerprint == first.KeyFingerprint {
		t.Fatal("expected rotation to produce a new key fingerprint")
	}
	if data, err := os.ReadFile(replicaPath); err != nil || string(data) != "baseline-bytes" {
		t.Fatalf("expected baseline replica preserved after rotation, got %q err=%v", string(data), err)
	}
	if dirOrFileExists(filepath.Join(dataDir, "gpuworks.db"+joinRotationSuffixOld)) || dirOrFileExists(filepath.Join(dataDir, "gpuworks.db"+joinRotationSuffixStaging)) {
		t.Fatal("expected no leftover .join.old or .join.staging after successful rotation")
	}

	// 6. Staging dir left from a crash before claim with empty token refuses token_required and KEEPS staging dir!
	stagingDir := filepath.Join(dataDir, "gpuworks.db"+joinRotationSuffixStaging)
	stagedInfo, _, err := createStagingJoinIdentity(t.Context(), dataDir, stagingDir, target)
	if err != nil {
		t.Fatalf("createStagingJoinIdentity: %v", err)
	}
	_, err = ReceiveClusterMaterials(t.Context(), cfg, target, "")
	assertRotationRefusal(t, err, "token_required")
	if !dirOrFileExists(stagingDir) {
		t.Fatal("expected .join.staging to remain on token_required refusal")
	}

	// 7. If the staging key WAS already admitted before crash, re-running even WITHOUT token recovers and completes swap without generating a 3rd key!
	mu.Lock()
	admitted[stagedInfo.KeyFingerprint] = target.Address
	mu.Unlock()
	resumed, err := ReceiveClusterMaterials(t.Context(), cfg, target, "")
	if err != nil {
		t.Fatalf("resuming already-claimed staging identity failed: %v", err)
	}
	if resumed.KeyFingerprint != stagedInfo.KeyFingerprint {
		t.Fatalf("expected resumed fingerprint %q (no 3rd key!), got %q", stagedInfo.KeyFingerprint, resumed.KeyFingerprint)
	}

	// 8. Crash right after publishJoinMaterials(stagingDir) and BEFORE
	// Renameat2(joinDir -> oldDir) must resume straight to Step 2 without EEXIST.
	stagedInfo2, stagedKey2, err := createStagingJoinIdentity(t.Context(), dataDir, stagingDir, target)
	if err != nil {
		t.Fatalf("createStagingJoinIdentity(2): %v", err)
	}
	stagedCSR2, err := identity.NewMemberCSR(stagedKey2)
	if err != nil {
		t.Fatal(err)
	}
	stagedCert2, err := auth.IssueMemberCertificate(stagedCSR2, stagedInfo2.KeyFingerprint, target.Address, "", now)
	if err != nil {
		t.Fatal(err)
	}
	snap2 := joinMaterialSnapshot{
		CertificatePEM: string(stagedCert2),
		Secrets: enrollment.BootstrapSecrets{
			ClusterID:        clusterID,
			Protocol:         proto.ClusterProtocolVersion,
			CACertificatePEM: string(caCert),
			CAKeyPEM:         string(caKey),
			MasterSecret:     []byte("0123456789abcdef0123456789abcdef"),
		},
	}
	if err := publishJoinMaterials(t.Context(), stagingDir, snap2, stagedInfo2, stagedKey2); err != nil {
		t.Fatalf("publishJoinMaterials(stagingDir): %v", err)
	}
	swapped, err := ReceiveClusterMaterials(t.Context(), cfg, target, "")
	if err != nil {
		t.Fatalf("resuming after publishJoinMaterials(stagingDir) failed (must not EEXIST): %v", err)
	}
	if swapped.KeyFingerprint != stagedInfo2.KeyFingerprint {
		t.Fatalf("expected swapped fingerprint %q, got %q", stagedInfo2.KeyFingerprint, swapped.KeyFingerprint)
	}
	if dirOrFileExists(stagingDir) {
		t.Fatal("expected stagingDir to be swapped into .join")
	}

	// 9. Rotation succeeds when EnrollmentURL changes (e.g. another cluster member)
	// while ClusterID, CAFingerprint, Protocol, and Address remain the same.
	srv2 := httptest.NewUnstartedServer(srv.Config.Handler)
	srv2.TLS = srv.TLS
	srv2.StartTLS()
	t.Cleanup(srv2.Close)

	mu.Lock()
	revoked[swapped.KeyFingerprint] = true
	validToken = "token-3"
	mu.Unlock()
	target2 := target
	target2.EnrollmentURL = srv2.URL + "/api/v1/cluster/enrollment/certificate"
	rotated2, err := ReceiveClusterMaterials(t.Context(), cfg, target2, "token-3")
	if err != nil {
		t.Fatalf("rotation with changed EnrollmentURL failed: %v", err)
	}
	if rotated2.KeyFingerprint == swapped.KeyFingerprint || rotated2.EnrollmentURL != target2.EnrollmentURL {
		t.Fatalf("unexpected rotated2=%+v", rotated2)
	}

	// 10. Baseline expiry during StartClusterRaft MUST fail BEFORE writing
	// gpuworks.db.dqlite/info.yaml so identity rotation is NOT wedged with
	// database_started (ADR 0137 decision 19).
	if _, startErr := StartClusterRaft(t.Context(), cfg, target2); startErr == nil {
		t.Fatal("expected StartClusterRaft to fail when baseline returns 403 expired")
	} else {
		var pe *messages.ProductError
		if !errors.As(startErr, &pe) || pe.Code() != messages.ErrorClusterJoinAdmissionExpired {
			t.Fatalf("expected %s, got %v", messages.ErrorClusterJoinAdmissionExpired, startErr)
		}
	}
	if has, err := hasRaftRecords(raftDir); err != nil || has {
		t.Fatalf("baseline failure must leave zero Raft records (no info.yaml), got has=%v err=%v", has, err)
	}
	mu.Lock()
	revoked[rotated2.KeyFingerprint] = true
	validToken = "token-4"
	mu.Unlock()
	rotated3, err := ReceiveClusterMaterials(t.Context(), cfg, target2, "token-4")
	if err != nil {
		t.Fatalf("identity rotation after baseline expiry must succeed, got %v", err)
	}
	if rotated3.KeyFingerprint == rotated2.KeyFingerprint {
		t.Fatal("expected rotation after baseline expiry to produce a new key")
	}

	// 11. Resuming a pre-existing .join.staging with a different EnrollmentURL
	// must atomically rewrite stagingDir/config.json before Step 2 swap so the
	// resulting .join/config.json carries the new EnrollmentURL.
	stagedOldURL, _, err := createStagingJoinIdentity(t.Context(), dataDir, stagingDir, target)
	if err != nil {
		t.Fatalf("createStagingJoinIdentity(old URL): %v", err)
	}
	mu.Lock()
	validToken = "token-5"
	mu.Unlock()
	resumedNewURL, err := ReceiveClusterMaterials(t.Context(), cfg, target2, "token-5")
	if err != nil {
		t.Fatalf("resuming pre-existing .join.staging with changed EnrollmentURL failed: %v", err)
	}
	if resumedNewURL.KeyFingerprint != stagedOldURL.KeyFingerprint {
		t.Fatalf("expected resumed staging fingerprint %q, got %q", stagedOldURL.KeyFingerprint, resumedNewURL.KeyFingerprint)
	}
	if resumedNewURL.EnrollmentURL != target2.EnrollmentURL {
		t.Fatalf("expected updated EnrollmentURL %q, got %q", target2.EnrollmentURL, resumedNewURL.EnrollmentURL)
	}
	onDiskCfg, err := readJoinConfigOnly(filepath.Join(dataDir, "gpuworks.db.join"))
	if err != nil || onDiskCfg.EnrollmentURL != target2.EnrollmentURL {
		t.Fatalf("on-disk .join/config.json EnrollmentURL=%q err=%v, want %q", onDiskCfg.EnrollmentURL, err, target2.EnrollmentURL)
	}

	// 12. Uncommitted .join (no materials.commit) with persistedURL == target.EnrollmentURL
	// whose key was admitted and revoked rotates cleanly to a fresh key.
	uncommittedDir := t.TempDir()
	_ = os.Chmod(uncommittedDir, 0o700)
	uncommittedCfg := Config{DataDir: uncommittedDir}
	prepUncommitted, err := PrepareClusterJoin(t.Context(), uncommittedCfg, target)
	if err != nil {
		t.Fatalf("PrepareClusterJoin(uncommitted): %v", err)
	}
	mu.Lock()
	admitted[prepUncommitted.KeyFingerprint] = target.Address
	revoked[prepUncommitted.KeyFingerprint] = true
	validToken = "token-6"
	mu.Unlock()
	rotSameURL, err := ReceiveClusterMaterials(t.Context(), uncommittedCfg, target, "token-6")
	if err != nil {
		t.Fatalf("rotation of revoked uncommitted .join (same URL) failed: %v", err)
	}
	if rotSameURL.KeyFingerprint == prepUncommitted.KeyFingerprint {
		t.Fatal("expected uncommitted same-URL rotation to produce a fresh key")
	}

	// 13. Uncommitted .join (no materials.commit) with persistedURL != target.EnrollmentURL
	// rejects when token == "" and rotates cleanly to target2 when token != "".
	uncommittedDir2 := t.TempDir()
	_ = os.Chmod(uncommittedDir2, 0o700)
	uncommittedCfg2 := Config{DataDir: uncommittedDir2}
	prepUncommitted2, err := PrepareClusterJoin(t.Context(), uncommittedCfg2, target)
	if err != nil {
		t.Fatalf("PrepareClusterJoin(uncommitted2): %v", err)
	}
	if _, err := ReceiveClusterMaterials(t.Context(), uncommittedCfg2, target2, ""); err == nil || !strings.Contains(err.Error(), "differs from the persisted target") {
		t.Fatalf("uncommitted .join with different URL and empty token: got %v", err)
	}
	mu.Lock()
	admitted[prepUncommitted2.KeyFingerprint] = target.Address
	revoked[prepUncommitted2.KeyFingerprint] = true
	validToken = "token-7"
	mu.Unlock()
	rotDiffURL, err := ReceiveClusterMaterials(t.Context(), uncommittedCfg2, target2, "token-7")
	if err != nil {
		t.Fatalf("rotation of revoked uncommitted .join (changed URL) failed: %v", err)
	}
	if rotDiffURL.KeyFingerprint == prepUncommitted2.KeyFingerprint || rotDiffURL.EnrollmentURL != target2.EnrollmentURL {
		t.Fatalf("unexpected rotDiffURL=%+v", rotDiffURL)
	}
}
