//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// upgradeClock is a proof worker's clock the test moves.
type upgradeClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *upgradeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *upgradeClock) set(at time.Time) {
	c.mu.Lock()
	c.at = at
	c.mu.Unlock()
}

// answerAt is one request through m's gate.
func (m *refusalMember) answerAt(method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	m.gate.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// assertUpgradeAnswer requires the cluster upgrade's answer.
func assertUpgradeAnswer(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalClusterUpgrade ||
		body.Code != "CLUSTER_UPGRADE_IN_PROGRESS" || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("%s: %d refusal %q code %q Retry-After %q, want the cluster upgrade's answer",
			what, rec.Code, rec.Header().Get(businessRefusalHeader), body.Code, rec.Header().Get("Retry-After"))
	}
}

// ADR 0109 decision 13 rule 2, on three real voters and the real proof. The
// two peers answer as members that await a cluster upgrade do, through the
// production refusal; the leader's renewals then reach no majority and no
// verdict. Before the window: the proof was blocked by the upgrade, so the
// refusals its stall causes say so instead of proof_headroom and
// proof_expired. A peer that cannot be reached is another cause, and the
// member keeps proof_expired.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestNativeRenewalBlockedByAnUpgradeAnswersAsTheUpgrade$'
func TestNativeRenewalBlockedByAnUpgradeAnswersAsTheUpgrade(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	clock := &upgradeClock{at: time.Now()}
	member := f.refusalMember(t, 0, clock.now, nil)
	hold := newClusterUpgradeHold(member.app.log)
	member.gate.hold = hold
	member.eligibility.SetUpgradeHold(hold)
	member.mustProve(t, ctx, "initial proof")
	provedAt := clock.now()
	margin, window := member.eligibility.ReadinessMargin(), member.eligibility.ProofWindow()

	// A peer that awaits the upgrade: its closed material listener's
	// refusal, as rule 1 has it.
	awaiting := newClusterUpgradeHold(nil)
	awaiting.awaitSchema()
	var mu sync.Mutex
	awaits := map[int]bool{}
	set := func(peers map[int]bool) {
		mu.Lock()
		awaits = peers
		mu.Unlock()
	}
	f.mu.Lock()
	f.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		await := awaits[index]
		mu.Unlock()
		if !await {
			return false
		}
		refuseUnstartedMaterialReceiver(w, awaiting)
		return true
	}
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.intercept = nil
		f.mu.Unlock()
	})

	set(map[int]bool{1: true, 2: true})
	if ready, err := member.eligibility.Reprove(ctx); ready || err == nil {
		t.Fatalf("a renewal with both peers awaiting the upgrade: ready=%t err=%v", ready, err)
	}
	if !hold.isBlocked() {
		t.Fatalf("both peers awaited the upgrade and the proof is not blocked by it; journal:\n%s", member.journal.String())
	}
	if !strings.Contains(member.journal.String(), "blocked by a cluster upgrade") || !strings.Contains(member.journal.String(), "awaits_upgrade") {
		t.Fatalf("the block is not logged with each peer's outcome:\n%s", member.journal.String())
	}
	// The admission it holds still serves: the upgrade only blocks renewals.
	if rec := member.answerAt(http.MethodGet, "/api/v1/nodes"); rec.Code != http.StatusNoContent {
		t.Fatalf("business before the proof ran out: %d %q", rec.Code, rec.Header().Get(businessRefusalHeader))
	}
	// Inside the readiness margin readyz says the upgrade, not proof_headroom.
	clock.set(provedAt.Add(window - margin/2))
	assertUpgradeAnswer(t, "readyz inside the margin", member.answerAt(http.MethodGet, "/api/v1/readyz"))
	// Past the window business, an agent's connect and readyz all say it.
	clock.set(provedAt.Add(window + time.Second))
	for _, path := range []string{"/api/v1/nodes", "/api/v1/agent/connect", "/api/v1/readyz", "/v1/chat/completions"} {
		assertUpgradeAnswer(t, path+" past the window", member.answerAt(http.MethodGet, path))
	}

	// One peer awaits the upgrade, the other drops the connection: that is
	// not the upgrade, and the member says the proof ran out.
	set(map[int]bool{1: true})
	f.down[2].Store(true)
	member.eligibility.Reprove(ctx)
	f.down[2].Store(false)
	if hold.isBlocked() {
		t.Fatal("a renewal with an unreachable peer was taken as blocked by the upgrade")
	}
	if rec := member.answerAt(http.MethodGet, "/api/v1/nodes"); rec.Code != http.StatusServiceUnavailable ||
		(rec.Header().Get(businessRefusalHeader) != refusalProofExpired && rec.Header().Get(businessRefusalHeader) != refusalProofMissing) {
		t.Fatalf("business with an unreachable peer: %d %q, want proof_expired", rec.Code, rec.Header().Get(businessRefusalHeader))
	}

	// Both await again, then the upgrade is over and they vote: the
	// successful renewal opens business and ends the state.
	set(map[int]bool{1: true, 2: true})
	member.eligibility.Reprove(ctx)
	if !hold.isBlocked() {
		t.Fatal("the proof is not blocked again once both peers await the upgrade")
	}
	assertUpgradeAnswer(t, "business blocked again", member.answerAt(http.MethodGet, "/api/v1/nodes"))
	set(nil)
	clock.set(time.Now())
	member.mustProve(t, ctx, "renewal after the upgrade")
	if hold.isBlocked() {
		t.Fatal("a successful renewal left the proof blocked by the upgrade")
	}
}
