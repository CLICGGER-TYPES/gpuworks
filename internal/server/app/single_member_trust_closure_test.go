//go:build linux && dqlite

package app

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func newSingleMemberClosureTestHarness(t *testing.T) (*App, http.Handler, *businessRefusals) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := &App{
		cfg:   Config{DataDir: dataDir},
		store: st,
	}
	if err := a.installSingleMemberTrustClosure(); err != nil {
		t.Fatalf("installSingleMemberTrustClosure: %v", err)
	}
	refusals := newBusinessRefusals()
	business := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/readyz":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/apikeys":
			_, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("test-"+time.Now().Format("150405.000000000"), 1)
			if err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	handler := memberServiceHandler(business, a, refusals)
	return a, handler, refusals
}

func callTestEndpoint(handler http.Handler, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

// GWKS-1160 (Option A). In single-member runtime, a negative trust-root
// verdict closes business (readyz and business routes refuse with 503
// proof_not_eligible and the store write barrier refuses business writes),
// does not reopen during the same pass, and automatically reopens once a
// subsequent clean verification pass succeeds without requiring a restart.
func TestSingleMemberTrustClosureClosesReadyzAndBusinessWritesAndAutoReopens(t *testing.T) {
	a, handler, _ := newSingleMemberClosureTestHarness(t)

	// Initially open: readyz 200, business HTTP write 201, direct store business write succeeds.
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusOK {
		t.Fatalf("initial readyz = %d, want 200", w.Code)
	}
	if w := callTestEndpoint(handler, http.MethodPost, "/api/v1/apikeys"); w.Code != http.StatusCreated {
		t.Fatalf("initial business write = %d (%q), want 201", w.Code, w.Body.String())
	}
	if err := a.store.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingKey("single.member.closure"), "open"); err != nil {
		t.Fatalf("initial direct store business write: %v", err)
	}

	// Simulate a pass where a negative trust-root verdict occurs.
	passEpoch := a.singleMemberTrustEpoch()
	a.invalidateCandidateMaterialEligibility(closeMaterialCheck)

	// readyz and business routes now refuse with 503 + proof_not_eligible.
	readyResp := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz")
	if readyResp.Code != http.StatusServiceUnavailable || readyResp.Header().Get("X-Gpuworks-Refusal") != refusalProofNotEligible {
		t.Fatalf("closed readyz = %d refusal=%q, want 503 %q", readyResp.Code, readyResp.Header().Get("X-Gpuworks-Refusal"), refusalProofNotEligible)
	}
	writeResp := callTestEndpoint(handler, http.MethodPost, "/api/v1/apikeys")
	if writeResp.Code != http.StatusServiceUnavailable || writeResp.Header().Get("X-Gpuworks-Refusal") != refusalProofNotEligible {
		t.Fatalf("closed business write = %d refusal=%q, want 503 %q", writeResp.Code, writeResp.Header().Get("X-Gpuworks-Refusal"), refusalProofNotEligible)
	}
	// Direct store business write is also refused by the business write barrier.
	directErr := a.store.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingKey("single.member.closure"), "blocked")
	if !errors.Is(directErr, store.ErrBusinessWritesClosed) {
		t.Fatalf("direct store business write while closed: err = %v, want %v", directErr, store.ErrBusinessWritesClosed)
	}
	// Liveness (/healthz) stays 200.
	if w := callTestEndpoint(handler, http.MethodGet, "/healthz"); w.Code != http.StatusOK {
		t.Fatalf("liveness while closed = %d, want 200", w.Code)
	}

	// Ending the same pass that issued the verdict (stale passEpoch) must NOT reopen.
	if a.reopenSingleMemberTrust(passEpoch) {
		t.Fatal("reopenSingleMemberTrust reopened with stale passEpoch from the verdict pass")
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz after stale-epoch reopen attempt = %d, want 503", w.Code)
	}

	// Next clean verification pass observes no new verdict and automatically reopens.
	cleanEpoch := a.singleMemberTrustEpoch()
	if !a.reopenSingleMemberTrust(cleanEpoch) {
		t.Fatal("reopenSingleMemberTrust did not reopen after a clean pass")
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusOK {
		t.Fatalf("reopened readyz = %d, want 200", w.Code)
	}
	if w := callTestEndpoint(handler, http.MethodPost, "/api/v1/apikeys"); w.Code != http.StatusCreated {
		t.Fatalf("reopened business write = %d (%q), want 201", w.Code, w.Body.String())
	}
	if err := a.store.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingKey("single.member.closure"), "reopened"); err != nil {
		t.Fatalf("reopened direct store business write: %v", err)
	}

	// Process stop closes permanently and cannot be reopened.
	a.closeBusinessAdmission(closeMemberStopping)
	if a.reopenSingleMemberTrust(a.singleMemberTrustEpoch()) {
		t.Fatal("reopenSingleMemberTrust reopened a stopping member")
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz while stopping = %d, want 503", w.Code)
	}
}

// GWKS-1160 + GWKS-1163. Exercises the real trust-root self-check against
// single-member closure:
//   - Pure ssh-hostkeys.json TOFU append never closes business.
//   - Mutating an existing host key or writing malformed JSON closes business
//     (readyz 503, business write refused).
//   - Repairing/republishing and running a clean recheck automatically reopens
//     business (readyz 200, business writes succeed).
func TestSingleMemberTrustClosureWithOwnMaterialCheckAndTOFU(t *testing.T) {
	ctx := t.Context()
	pub := `{"10.0.0.1:22":"SHA256:host1"}`
	dataDir, replicas, _, _, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, &pub)

	st, err := store.Open(filepath.Join(dataDir, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Helper to publish the current disk inventory as member 1's manifest in DB.
	publishCurrent := func() {
		t.Helper()
		inv := scanTOFUFixture(t, dataDir, true)
		local := map[string]string{}
		for _, f := range inv.Files {
			if f.Class == MaterialMasterSecret || f.Class == MaterialMemberIdentity {
				continue
			}
			body, err := os.ReadFile(f.Path)
			if err != nil {
				t.Fatal(err)
			}
			copyPath := filepath.Join(replicas, f.SHA256[:2], f.SHA256)
			if err := os.MkdirAll(filepath.Dir(copyPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(copyPath, body, 0o600); err != nil {
				t.Fatal(err)
			}
			local[f.SHA256] = copyPath
		}
		raw, err := buildMaterialManifest(dataDir, inv, local, expected, memberID, key)
		if err != nil {
			t.Fatal(err)
		}
		digest := materialTestDigest(raw)
		mPath := filepath.Join(replicas, digest[:2], digest)
		if err := os.MkdirAll(filepath.Dir(mPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		rec := store.MaterialManifestRecord{
			SourceMemberID: int64(memberID), ClusterID: expected.ClusterID, SourceKey: key,
			Digest: digest, Bytes: int64(len(raw)), RecordedAt: time.Now().UTC(),
		}
		if err := st.DB().Save(&rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	publishCurrent()

	a := &App{cfg: Config{DataDir: dataDir}, store: st}
	if err := a.installSingleMemberTrustClosure(); err != nil {
		t.Fatal(err)
	}
	refusals := newBusinessRefusals()
	business := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/readyz":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/apikeys":
			if _, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("k-"+time.Now().Format("150405.000000000"), 1); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
		}
	})
	handler := memberServiceHandler(business, a, refusals)

	runCheck := func(republishOnAllowed bool) error {
		t.Helper()
		epoch := a.singleMemberTrustEpoch()
		a.materials.Stability.Begin()
		inv := scanTOFUFixture(t, dataDir, true)
		err := checkOwnPublishedMaterial(ctx, dataDir, st, memberID, key, expected, inv, &a.materials.Stability)
		if err != nil && materialReplicationFailureInvalidates(err) {
			a.invalidateCandidateMaterialEligibility(closeMaterialCheck)
			return err
		}
		if errors.Is(err, errMaterialSSHHostKeysTOFUAppend) && republishOnAllowed {
			publishCurrent()
			err = nil
		}
		if err == nil {
			a.reopenSingleMemberTrust(epoch)
		}
		return err
	}

	// 1. Pure TOFU append on ssh-hostkeys.json via real FileHostKeyStore -> never closes!
	hkStore, err := provision.NewFileHostKeyStore(filepath.Join(dataDir, sshHostKeysMaterialPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := hkStore.Put("10.0.0.2:22", "SHA256:host2"); err != nil {
		t.Fatal(err)
	}
	if err := runCheck(true); err != nil {
		t.Fatalf("pure TOFU append check failed: %v", err)
	}
	if a.singleMemberTrustClosed() || a.singleMemberTrustEpoch() != 0 {
		t.Fatalf("pure TOFU append closed single member: closed=%v epoch=%d", a.singleMemberTrustClosed(), a.singleMemberTrustEpoch())
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusOK {
		t.Fatalf("readyz after TOFU append = %d, want 200", w.Code)
	}
	if w := callTestEndpoint(handler, http.MethodPost, "/api/v1/apikeys"); w.Code != http.StatusCreated {
		t.Fatalf("business write after TOFU append = %d, want 201", w.Code)
	}

	// 2. Malformed ssh-hostkeys.json -> closes once stable, stays closed until repaired.
	hkPath := filepath.Join(dataDir, sshHostKeysMaterialPath)
	if err := os.WriteFile(hkPath, []byte(`{"10.0.0.1:22":`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(hkPath, old, old)
	// First sighting: pending stability; second sighting: stable negative verdict.
	_ = runCheck(false)
	if err := runCheck(false); !errors.Is(err, errMaterialSSHHostKeysMalformed) {
		t.Fatalf("malformed ssh-hostkeys.json check = %v, want %v", err, errMaterialSSHHostKeysMalformed)
	}
	if !a.singleMemberTrustClosed() {
		t.Fatal("malformed ssh-hostkeys.json did not close single member")
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz after malformed ssh-hostkeys.json = %d, want 503", w.Code)
	}
	if w := callTestEndpoint(handler, http.MethodPost, "/api/v1/apikeys"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("business write after malformed ssh-hostkeys.json = %d, want 503", w.Code)
	}

	// 3. Operator repairs ssh-hostkeys.json -> clean check passes and automatically reopens!
	repaired := `{"10.0.0.1:22":"SHA256:host1","10.0.0.2:22":"SHA256:host2"}`
	if err := os.WriteFile(hkPath, []byte(repaired), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runCheck(false); err != nil {
		t.Fatalf("repaired ssh-hostkeys.json check failed: %v", err)
	}
	if a.singleMemberTrustClosed() {
		t.Fatal("single member did not automatically reopen after trust-root repair")
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusOK {
		t.Fatalf("readyz after repair = %d, want 200", w.Code)
	}
	if w := callTestEndpoint(handler, http.MethodPost, "/api/v1/apikeys"); w.Code != http.StatusCreated {
		t.Fatalf("business write after repair = %d, want 201", w.Code)
	}

	// 4. Existing host key mutated -> negative verdict closes single member,
	// republishing keeps it closed until next clean recheck, then auto-reopens.
	mutated := `{"10.0.0.1:22":"SHA256:evil","10.0.0.2:22":"SHA256:host2"}`
	if err := os.WriteFile(hkPath, []byte(mutated), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(hkPath, old, old)
	_ = runCheck(false)
	if err := runCheck(false); err == nil || !materialReplicationFailureInvalidates(err) {
		t.Fatalf("mutated host key check = %v, want negative verdict", err)
	}
	if !a.singleMemberTrustClosed() {
		t.Fatal("mutated host key did not close single member")
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz after host key mutation = %d, want 503", w.Code)
	}
	// Operator repairs/republishes the trust root; next clean check reopens.
	publishCurrent()
	if err := runCheck(false); err != nil {
		t.Fatalf("clean recheck after republication failed: %v", err)
	}
	if a.singleMemberTrustClosed() {
		t.Fatal("single member did not automatically reopen after republication + clean recheck")
	}
	if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusOK {
		t.Fatalf("readyz after reopen = %d, want 200", w.Code)
	}
	if w := callTestEndpoint(handler, http.MethodPost, "/api/v1/apikeys"); w.Code != http.StatusCreated {
		t.Fatalf("business write after reopen = %d, want 201", w.Code)
	}
}

func TestSingleMemberTrustClosureIgnoresOriginRegistration(t *testing.T) {
	a, handler, _ := newSingleMemberClosureTestHarness(t)
	for _, cause := range []admissionCloseCause{closeOwnOriginChanged, closeOriginRegistered} {
		a.invalidateCandidateMaterialEligibility(cause)
		if a.singleMemberTrustClosed() {
			t.Fatalf("cause %s closed single-member business admission", cause)
		}
		if w := callTestEndpoint(handler, http.MethodGet, "/api/v1/readyz"); w.Code != http.StatusOK {
			t.Fatalf("readyz after %s = %d, want 200", cause, w.Code)
		}
		if err := a.store.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), store.SettingKey("single.member.origin"), string(cause)); err != nil {
			t.Fatalf("store business write after %s: %v", cause, err)
		}
	}
}
