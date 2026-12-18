//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func generationCall(t *testing.T, handler http.Handler, peer *x509.Certificate, body string) (int, string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, enrollment.ClusterGenerationPath, strings.NewReader(body))
	if peer != nil {
		request.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{peer}}
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

// The generation question is answered to any certificate the cluster's
// authority issued, admitted or not, with this member's generation; a
// higher generation in the question supersedes this member; a malformed
// question or a certificate of another authority gets nothing.
//
//	go test -tags dqlite,nosqlite3 -run '^TestClusterGenerationQuestion$' ./internal/server/app/
func TestClusterGenerationQuestion(t *testing.T) {
	fixture := newClosedFactsTLSFixture(t)
	clusterID := fixture.bundle.info.ClusterID
	fixture.bundle.info.Generation = 4
	var log strings.Builder
	watch := newMemberGenerationWatch(fixture.bundle, slog.New(slog.NewTextHandler(&log, nil)))
	handler, err := clusterGenerationHandler(fixture.bundle, newMaterialRequestTracker(), watch)
	if err != nil {
		t.Fatal(err)
	}
	question := func(cluster string, generation uint64) string {
		raw, err := enrollment.EncodeClusterGeneration(enrollment.ClusterGeneration{ClusterID: cluster, Generation: generation})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	want := `{"cluster_id":"` + clusterID + `","generation":"4"}` + "\n"
	// otherPair holds no admission in this fixture: it is answered all the same.
	for name, peer := range map[string]*x509.Certificate{"admitted": fixture.requesterPair.Leaf, "not admitted": fixture.otherPair.Leaf} {
		if code, body := generationCall(t, handler, peer, question(clusterID, 4)); code != http.StatusOK || body != want {
			t.Fatalf("%s: %d %q, want %q", name, code, body, want)
		}
	}
	// Before the database's generation is read nothing is compared.
	if code, _ := generationCall(t, handler, fixture.requesterPair.Leaf, question(clusterID, 9)); code != http.StatusOK || watch.Err() != nil {
		t.Fatalf("compared before the database was read: %d %v", code, watch.Err())
	}
	watch.NoteStored(2)
	for name, body := range map[string]string{
		"no certificate": "", "malformed": `{"cluster_id":"` + clusterID + `","generation":5}`, "empty": ``,
	} {
		peer := fixture.requesterPair.Leaf
		if name == "no certificate" {
			peer, body = nil, question(clusterID, 9)
		}
		if code, answer := generationCall(t, handler, peer, body); code == http.StatusOK || strings.Contains(answer, `"generation"`) {
			t.Fatalf("%s: %d %q", name, code, answer)
		}
	}
	other := newClosedFactsTLSFixture(t)
	if code, _ := generationCall(t, handler, other.requesterPair.Leaf, question(clusterID, 9)); code != http.StatusForbidden || watch.Err() != nil {
		t.Fatalf("another authority's certificate: %d, superseded %v", code, watch.Err())
	}
	if watch.Err() != nil {
		t.Fatal("superseded by a refused question")
	}
	// Another cluster's higher generation, or this cluster's equal one, is ignored.
	generationCall(t, handler, fixture.requesterPair.Leaf, question(strings.Repeat("b", 32), 9))
	generationCall(t, handler, fixture.requesterPair.Leaf, question(clusterID, 4))
	if watch.Err() != nil {
		t.Fatalf("superseded by %v", watch.Err())
	}
	if code, body := generationCall(t, handler, fixture.otherPair.Leaf, question(clusterID, 9)); code != http.StatusOK || body != want {
		t.Fatalf("superseding question: %d %q", code, body)
	}
	var superseded *clustergeneration.SupersededError
	if err := watch.Err(); !errors.As(err, &superseded) || superseded.Generation != 4 || superseded.SupersedingGeneration != 9 || superseded.Peer != "127.0.0.1" {
		t.Fatalf("after a higher generation: %v", err)
	}
	if !strings.Contains(log.String(), "this member's data is superseded by a restore of the cluster") || !strings.Contains(log.String(), "superseding_generation=9") || !strings.Contains(log.String(), messages.ErrorClusterDataSuperseded) {
		t.Fatalf("log:\n%s", log.String())
	}
	if !listenerObservationPath(enrollment.ClusterGenerationPath) {
		t.Fatal("the generation question would move to the prepared routes")
	}
}

// A proof that ends on the superseded refusal closes admission at once; the
// gate and the member handler answer readiness and business with 503, the
// refusal code cluster_data_superseded without Retry-After and the coded
// body; no later proof reopens it while the verdict stands.
//
//	go test -tags dqlite,nosqlite3 -run '^TestSupersededMemberRefusesWithItsCode$' ./internal/server/app/
func TestSupersededMemberRefusesWithItsCode(t *testing.T) {
	watch := clustergeneration.New(strings.Repeat("a", 32), 3, nil)
	watch.NoteStored(3)
	proofs := 0
	eligibility := newMaterialEligibility(time.Now, func(context.Context) (bool, error) {
		proofs++
		if err := watch.Err(); err != nil {
			return false, err
		}
		return true, nil
	}, time.Hour)
	if ready, err := eligibility.Reprove(t.Context()); !ready || err != nil || !eligibility.Eligible() {
		t.Fatalf("first proof: %v %v", ready, err)
	}
	watch.Observe("192.0.2.7", strings.Repeat("a", 32), 1765000000000)
	if ready, err := eligibility.Reprove(t.Context()); ready || !errors.Is(err, clustergeneration.ErrSuperseded) {
		t.Fatalf("proof after the verdict: %v %v", ready, err)
	}
	if eligibility.Eligible() || eligibility.refusedAs() != refusalDataSuperseded {
		t.Fatalf("eligible %v refusal %q", eligibility.Eligible(), eligibility.refusedAs())
	}
	gate := newBusinessHandlerGate()
	gate.refusals = newBusinessRefusals()
	gate.requireMaterialEligibility()
	gate.setMaterialEligibility(eligibility)
	gate.setBusinessHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, path := range []string{"/api/v1/readyz", "/api/v1/nodes", agentConnectPath} {
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != "cluster_data_superseded" || rec.Header().Get("Retry-After") != "" {
			t.Fatalf("%s: %d refusal %q Retry-After %q", path, rec.Code, rec.Header().Get(businessRefusalHeader), rec.Header().Get("Retry-After"))
		}
		var body struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
			Retry  *bool          `json:"retry"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: body %q: %v", path, rec.Body.String(), err)
		}
		// The refusal's one shape, not retryable: someone has to act (ADR
		// 0147 decision 3 A).
		if body.Code != "CLUSTER_DATA_SUPERSEDED" || body.Retry == nil || *body.Retry || body.Params["generation"] != "3" || body.Params["superseding_generation"] != "1765000000000" || body.Params["peer"] != "192.0.2.7" || len(body.Params) != 3 {
			t.Fatalf("%s: body %s", path, rec.Body.String())
		}
	}
	// Liveness still answers.
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("liveness: %d", rec.Code)
	}
	before := proofs
	if ready, _ := eligibility.Reprove(t.Context()); ready || eligibility.Eligible() || proofs != before+1 {
		t.Fatalf("a later proof reopened a superseded member")
	}
	// The superseded state is one an operator ends: a reopening does not
	// hide it behind the upgrade's code.
	hold := newClusterUpgradeHold(nil)
	if hold.answersAsUpgrade(refusalDataSuperseded) {
		t.Fatal("answered as an upgrade")
	}
}

// A restore records its generation in the restored member's identity; a
// lower one never replaces it, and the rest of the record stays as it was.
//
//	go test -tags dqlite,nosqlite3 -run '^TestRecordEnrollmentGeneration$' ./internal/server/app/
func TestRecordEnrollmentGeneration(t *testing.T) {
	dir := t.TempDir()
	enrollmentDir := filepath.Join(dir, "cluster-enrollment")
	if err := os.MkdirAll(enrollmentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(enrollmentDir, "config.json")
	original := EnrollmentInfo{ClusterID: strings.Repeat("a", 32), CAFingerprint: strings.Repeat("b", 64), Protocol: 1, ListenAddress: "127.0.0.1:9443", PublicURL: "https://127.0.0.1:9443", StorageTier: "slow-storage"}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "generation") {
		t.Fatalf("a member never restored writes a generation: %s", raw)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	read := func() EnrollmentInfo {
		t.Helper()
		info, ok, err := readStatusEnrollment(dir)
		if err != nil || !ok {
			t.Fatalf("read: %v %v", ok, err)
		}
		return info
	}
	if err := recordEnrollmentGeneration(dir, 1765000000000); err != nil {
		t.Fatal(err)
	}
	want := original
	want.Generation = 1765000000000
	if got := read(); got != want {
		t.Fatalf("after recording: %+v", got)
	}
	if err := recordEnrollmentGeneration(dir, 5); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.Generation != 1765000000000 {
		t.Fatalf("a lower generation replaced the record: %d", got.Generation)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record mode: %v %v", info, err)
	}
	// The storage tier rewrite keeps the generation.
	if _, err := RecordStorageTier(dir, "standard"); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.Generation != 1765000000000 || got.StorageTier != "" {
		t.Fatalf("after a tier change: %+v", got)
	}
	if err := recordEnrollmentGeneration(t.TempDir(), 1); err == nil {
		t.Fatal("recorded a generation on an installation that is no member")
	}
}

// The floor of a restored generation is above the identity's and no lower
// than the clock in milliseconds.
func TestRestoredGenerationFloor(t *testing.T) {
	at := time.UnixMilli(1765000000000)
	if got := restoredGenerationFloor(0, at); got != 1765000000000 {
		t.Fatalf("floor = %d", got)
	}
	if got := restoredGenerationFloor(1865000000000, at); got != 1865000000001 {
		t.Fatalf("floor above a later identity = %d", got)
	}
	if got := restoredGenerationFloor(3, time.Unix(0, 0)); got != 4 {
		t.Fatalf("floor without a clock = %d", got)
	}
}
