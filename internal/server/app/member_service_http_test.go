//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestHealthyFollowerAcceptsTheEngineCatalog(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	leader := false
	st.SetLocalSchedulingLeader(func(context.Context) (bool, error) { return leader, nil })
	signer, token := memberAdminSession(t, st, "member-service-entry")
	refusals := &businessRefusals{recoveryEvery: time.Nanosecond}
	refusals.log.Store(slog.New(slog.NewTextHandler(io.Discard, nil)))
	member, entry := memberHealthEntry(t, st, signer, refusals)

	public := requestMemberEntry(entry, http.MethodGet, "/healthz", "")
	if public.Code != http.StatusOK {
		t.Fatalf("public probe status = %d, body %s", public.Code, public.Body.String())
	}
	var publicBody map[string]any
	if err := json.Unmarshal(public.Body.Bytes(), &publicBody); err != nil {
		t.Fatal(err)
	}
	if publicBody["status"] != "ok" {
		t.Fatalf("public probe status field = %#v", publicBody["status"])
	}
	for _, key := range []string{"live", "business_ready", "schedulable", "entry_candidate"} {
		if _, ok := publicBody[key]; ok {
			t.Fatalf("public probe included %s: %s", key, public.Body.String())
		}
	}
	t.Log("public /healthz stays the liveness payload")

	open := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", "")
	if open.Code != http.StatusUnauthorized {
		t.Fatalf("management health without a token = %d, body %s", open.Code, open.Body.String())
	}
	if strings.Contains(open.Body.String(), "business_ready") || strings.Contains(open.Body.String(), "schedulable") || strings.Contains(open.Body.String(), "entry_candidate") {
		t.Fatalf("unauthenticated management health exposed member answers: %s", open.Body.String())
	}
	t.Log("management health without a token stays 401")

	follower := readMemberHealth(t, entry, token)
	if !follower.Live || !follower.BusinessReady || follower.Schedulable {
		t.Fatalf("healthy follower answers = %+v", follower)
	}
	// The count of refused business per reason is part of the authenticated
	// answer once there is one, under exactly this key and these values, and
	// never of the other two answers.
	if none := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token); none.Code != http.StatusOK || strings.Contains(none.Body.String(), "business_refusals") {
		t.Fatalf("health with no refusal: %d %s", none.Code, none.Body.String())
	}
	for range 3 {
		refusals.record(refusalNoKnownLeader)
	}
	refusals.record(refusalClusterUpgrade)
	counted := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token)
	if wire := `"business_refusals":{"cluster_upgrade":1,"no_known_leader":3}`; counted.Code != http.StatusOK || strings.Count(counted.Body.String(), wire) != 1 {
		t.Fatalf("authenticated health lacks %s: %d %s", wire, counted.Code, counted.Body.String())
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz"} {
		if anonymous := requestMemberEntry(entry, http.MethodGet, path, ""); strings.Contains(anonymous.Body.String(), "business_refusals") || strings.Contains(anonymous.Body.String(), "no_known_leader") {
			t.Fatalf("%s without a token exposed the refusal counts: %s", path, anonymous.Body.String())
		}
	}
	engines := requestMemberEntry(entry, http.MethodGet, "/api/v1/engines", token)
	var catalog struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if engines.Code != http.StatusOK || json.Unmarshal(engines.Body.Bytes(), &catalog) != nil || len(catalog.Items) == 0 || catalog.Total != len(catalog.Items) || catalog.Items[0].Name == "" {
		t.Fatalf("follower engine catalog = %d %.300s", engines.Code, engines.Body.String())
	}
	t.Log("healthy follower is live and business-ready, is not the scheduler, and the engine catalog returns 200")

	leader = true
	setMaterialEligibility(member, newMaterialEligibility(time.Now, func(context.Context) (bool, error) {
		return false, nil
	}, time.Second))
	withoutMaterials := readMemberHealth(t, entry, token)
	if !withoutMaterials.Live || withoutMaterials.BusinessReady || !withoutMaterials.Schedulable {
		t.Fatalf("leader without materials = %+v", withoutMaterials)
	}
	refused := requestMemberEntry(entry, http.MethodGet, "/api/v1/engines", token)
	if refused.Code != http.StatusServiceUnavailable || !strings.Contains(refused.Body.String(), `"code":"CLUSTER_MEMBER_NOT_READY"`) {
		t.Fatalf("leader without materials catalog = %d %s", refused.Code, refused.Body.String())
	}
	stillUp := requestMemberEntry(entry, http.MethodGet, "/healthz", "")
	if stillUp.Code != http.StatusOK || strings.Contains(stillUp.Body.String(), "business_ready") || strings.Contains(stillUp.Body.String(), "entry_candidate") {
		t.Fatalf("liveness changed while business was refused: %d %s", stillUp.Code, stillUp.Body.String())
	}
	t.Log("scheduling leader without a current material proof stays schedulable, and the engine catalog returns 503")

	setMaterialEligibility(member, nil)
	st.NoteClusterSessionRoute(store.ClusterSessionRoute{ID: 3, Key: []byte("member-key")})
	withoutSession := readMemberHealth(t, entry, token)
	if !withoutSession.Live || withoutSession.BusinessReady || !withoutSession.Schedulable {
		t.Fatalf("leader without a session listen = %+v", withoutSession)
	}
	refusedSession := requestMemberEntry(entry, http.MethodGet, "/api/v1/engines", token)
	if refusedSession.Code != http.StatusServiceUnavailable {
		t.Fatalf("leader without a session listen catalog = %d %s", refusedSession.Code, refusedSession.Body.String())
	}
	t.Log("scheduling leader whose session listen is empty stays schedulable, and the engine catalog returns 503")

	st.NoteClusterSessionRoute(store.ClusterSessionRoute{ID: 3, Key: []byte("member-key"), Listen: "127.0.0.1:9101"})
	ready := readMemberHealth(t, entry, token)
	if !ready.Live || !ready.BusinessReady || !ready.Schedulable {
		t.Fatalf("ready leader = %+v", ready)
	}
	accepted := requestMemberEntry(entry, http.MethodGet, "/api/v1/engines", token)
	if accepted.Code != http.StatusOK {
		t.Fatalf("ready leader catalog = %d %s", accepted.Code, accepted.Body.String())
	}
	t.Log("scheduling leader with materials and a session listen is live, business-ready, and schedulable, and the engine catalog returns 200")
}

type memberAnswers struct {
	Live          bool
	BusinessReady bool
	Schedulable   bool
}

func readMemberHealth(t *testing.T, entry http.Handler, token string) memberAnswers {
	t.Helper()
	rec := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("management health = %d %s", rec.Code, rec.Body.String())
	}
	var payload memberHealthWire
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Status != "ok" || payload.Live == nil || payload.BusinessReady == nil || payload.Schedulable == nil {
		t.Fatalf("management health = %s", rec.Body.String())
	}
	return memberAnswers{Live: *payload.Live, BusinessReady: *payload.BusinessReady, Schedulable: *payload.Schedulable}
}

func setMaterialEligibility(member *App, eligibility *materialEligibility) {
	member.materialEligibilityMu.Lock()
	member.materialEligibility = eligibility
	member.materialEligibilityMu.Unlock()
}

func TestFailedEntryCheckLeavesTheCandidateSet(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	leader := false
	st.SetLocalSchedulingLeader(func(context.Context) (bool, error) { return leader, nil })
	signer, token := memberAdminSession(t, st, "entry-check")
	refusals, _ := newTestRefusals(time.Nanosecond)
	member, entry := memberHealthEntry(t, st, signer, refusals)

	public := requestMemberEntry(entry, http.MethodGet, "/healthz", "")
	if public.Code != http.StatusOK || strings.Contains(public.Body.String(), "entry_candidate") {
		t.Fatalf("public probe = %d %s", public.Code, public.Body.String())
	}
	t.Log("public /healthz stays the liveness payload")

	open := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", "")
	if open.Code != http.StatusUnauthorized || strings.Contains(open.Body.String(), "entry_candidate") {
		t.Fatalf("management health without a token = %d %s", open.Code, open.Body.String())
	}

	follower := readEntryHealth(t, entry, token)
	if !follower.Live || !follower.BusinessReady || follower.Schedulable || !follower.EntryCandidate {
		t.Fatalf("follower without a check = %+v", follower)
	}
	t.Log("a business-ready follower with no entry check stays a candidate and is not the scheduler")

	member.SetEntryCheck(func(context.Context) error { return nil }, time.Second)
	passed := readEntryHealth(t, entry, token)
	if !passed.Live || !passed.BusinessReady || passed.Schedulable || !passed.EntryCandidate {
		t.Fatalf("finished check on a follower = %+v", passed)
	}
	t.Log("a check that finishes in time leaves the follower in the candidate set without scheduling authority")

	var calls atomic.Int32
	member.SetEntryCheck(func(context.Context) error {
		calls.Add(1)
		return errors.New("entry check failed")
	}, time.Second)
	engines := requestMemberEntry(entry, http.MethodGet, "/api/v1/engines", token)
	if engines.Code != http.StatusOK || calls.Load() != 0 {
		t.Fatalf("engine catalog = %d, check calls = %d, body %s", engines.Code, calls.Load(), engines.Body.String())
	}
	failed := readEntryHealth(t, entry, token)
	if calls.Load() != 1 || failed.EntryCandidate || !failed.Live || !failed.BusinessReady || failed.Schedulable {
		t.Fatalf("failed check = %+v calls=%d", failed, calls.Load())
	}
	t.Log("a failed check removes the follower from the candidates while liveness, business readiness, and scheduling stay unchanged, and the engine catalog still returns 200")

	member.SetEntryCheck(func(context.Context) error { return nil }, 0)
	noTime := readEntryHealth(t, entry, token)
	if noTime.EntryCandidate || !noTime.BusinessReady || noTime.Schedulable {
		t.Fatalf("check with no time left = %+v", noTime)
	}
	t.Log("a check that has no time to finish removes the follower from the candidates")

	leader = true
	member.SetEntryCheck(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}, time.Millisecond)
	timedOut := readEntryHealth(t, entry, token)
	if timedOut.EntryCandidate || !timedOut.Live || !timedOut.BusinessReady || !timedOut.Schedulable {
		t.Fatalf("timed out check on the scheduling leader = %+v", timedOut)
	}
	t.Log("a check that does not finish before its deadline removes the scheduling leader from the candidates without a leadership change")

	member.SetEntryCheck(func(context.Context) error { return nil }, time.Second)
	setMaterialEligibility(member, newMaterialEligibility(time.Now, func(context.Context) (bool, error) {
		return false, nil
	}, time.Second))
	notReady := readEntryHealth(t, entry, token)
	if notReady.EntryCandidate || notReady.BusinessReady || !notReady.Schedulable {
		t.Fatalf("leader without materials = %+v", notReady)
	}
	refused := requestMemberEntry(entry, http.MethodGet, "/api/v1/engines", token)
	if refused.Code != http.StatusServiceUnavailable {
		t.Fatalf("leader without materials catalog = %d %s", refused.Code, refused.Body.String())
	}
	t.Log("a finished check does not keep a scheduling leader in the candidate set when the material proof is not current")

	setMaterialEligibility(member, nil)
	restored := readEntryHealth(t, entry, token)
	if !restored.EntryCandidate || !restored.Live || !restored.BusinessReady || !restored.Schedulable {
		t.Fatalf("restored leader = %+v", restored)
	}
	t.Log("a later check that finishes puts the business-ready scheduling leader back in the candidate set")

	member.SetEntryCheck(nil, time.Second)
	cleared := readEntryHealth(t, entry, token)
	if !cleared.EntryCandidate || !cleared.Schedulable {
		t.Fatalf("cleared check = %+v", cleared)
	}
	t.Log("clearing the check leaves the business-ready member in the candidate set")
}

type entryAnswers struct {
	Live           bool
	BusinessReady  bool
	Schedulable    bool
	EntryCandidate bool
}

func readEntryHealth(t *testing.T, entry http.Handler, token string) entryAnswers {
	t.Helper()
	rec := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("management health = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "priority") {
		t.Fatalf("management health kept a priority: %s", rec.Body.String())
	}
	var payload memberHealthWire
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Status != "ok" || payload.Live == nil || payload.BusinessReady == nil || payload.Schedulable == nil || payload.EntryCandidate == nil {
		t.Fatalf("management health = %s", rec.Body.String())
	}
	return entryAnswers{
		Live:           *payload.Live,
		BusinessReady:  *payload.BusinessReady,
		Schedulable:    *payload.Schedulable,
		EntryCandidate: *payload.EntryCandidate,
	}
}

func requestMemberEntry(entry http.Handler, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	entry.ServeHTTP(rec, req)
	return rec
}

// memberHealthWire is the authenticated health document a member answers:
// the server's health fields plus the member's own answers.
type memberHealthWire struct {
	Status         string `json:"status"`
	Live           *bool  `json:"live"`
	BusinessReady  *bool  `json:"business_ready"`
	Schedulable    *bool  `json:"schedulable"`
	EntryCandidate *bool  `json:"entry_candidate"`
}

// memberHealthEntry is a business-ready member's handler in front of its API
// router, wired as the member's business App is.
func memberHealthEntry(t *testing.T, st *store.Store, signer *auth.TokenSigner, refusals *businessRefusals) (*App, http.Handler) {
	t.Helper()
	member := &App{store: st}
	member.ha = &memberRuntime{business: member, refusals: refusals}
	return member, member.memberHandler(api.Router(api.Deps{Store: st, AuthSigner: signer, Health: api.HealthHooks{MemberAnswers: member.memberHealthAnswers(), ClusterClock: member.memberClusterClock()}}))
}

// A member whose database node has lost the majority answers readyz 503
// no_known_leader (ADR 0109 decision 14), so its authenticated health does not
// say it is ready or an entry candidate either (GWKS-674); a node that knows
// its leader again, or one that is no voter, leaves both as they were.
func TestMemberHealthFollowsTheNodeLeaderVerdict(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	st.SetLocalSchedulingLeader(func(context.Context) (bool, error) { return false, nil })
	signer, token := memberAdminSession(t, st, "node-leader")
	refusals, _ := newTestRefusals(time.Nanosecond)
	member, entry := memberHealthEntry(t, st, signer, refusals)
	now := time.Now()
	var node atomic.Pointer[cluster.NodeLeader]
	node.Store(&cluster.NodeLeader{Known: true})
	runtime := member.ha.(*memberRuntime)
	runtime.forward = &memberForward{readiness: &memberReadiness{
		node: func() cluster.NodeLeader { return *node.Load() },
		hold: 2 * time.Second,
		now:  func() time.Time { return now },
	}}
	for _, tc := range []struct {
		name  string
		node  cluster.NodeLeader
		ready bool
	}{
		{"a node that knows its leader", cluster.NodeLeader{Known: true}, true},
		{"a node within the hold", cluster.NodeLeader{Since: now.Add(-time.Second)}, true},
		{"a node past the hold", cluster.NodeLeader{Since: now.Add(-3 * time.Second)}, false},
		{"a node that stepped down for want of a majority", cluster.NodeLeader{Since: now, NoMajority: true}, false},
		{"a node that is no voter", cluster.NodeLeader{Since: now.Add(-time.Hour), NonVoter: true}, true},
	} {
		node.Store(&tc.node)
		got := readEntryHealth(t, entry, token)
		if !got.Live || got.BusinessReady != tc.ready || got.EntryCandidate != tc.ready || got.Schedulable {
			t.Errorf("%s: %+v, want business_ready and entry_candidate %t", tc.name, got, tc.ready)
		}
	}
}

// A member's authenticated health says business_ready and entry_candidate
// only while its background business read is ready, as readyz answers
// (ADR 0109 decision 3, GWKS-674): a failed, late or not yet running reader
// makes both false.
func TestMemberHealthFollowsTheReadsVerdict(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	st.SetLocalSchedulingLeader(func(context.Context) (bool, error) { return false, nil })
	signer, token := memberAdminSession(t, st, "reads-verdict")
	refusals, _ := newTestRefusals(time.Nanosecond)
	member, entry := memberHealthEntry(t, st, signer, refusals)
	base := time.Now()
	const bound = time.Second
	probe := newBusinessReadsProbe(func(context.Context) error { return nil }, bound)
	probe.now = func() time.Time { return base }
	runtime := member.ha.(*memberRuntime)
	runtime.forward = &memberForward{readiness: &memberReadiness{
		node:  func() cluster.NodeLeader { return cluster.NodeLeader{Known: true} },
		hold:  2 * time.Second,
		reads: probe,
		now:   func() time.Time { return base },
	}}
	for _, tc := range []struct {
		name    string
		running bool
		state   func(p *businessReadsProbe)
		ready   bool
	}{
		{"a reader that has not started", false, func(p *businessReadsProbe) {}, false},
		{"a reader whose last read succeeded", true, func(p *businessReadsProbe) {
			p.finished, p.verdict, p.started = true, businessReadsReady, time.Time{}
		}, true},
		{"a reader whose last read failed", true, func(p *businessReadsProbe) {
			p.finished, p.verdict, p.started = true, businessReadsFailed, time.Time{}
		}, false},
		{"a stopped reader whose last read was ready", false, func(p *businessReadsProbe) {
			p.finished, p.verdict, p.started = true, businessReadsReady, time.Time{}
		}, false},
		{"a reader whose read is past its bound", true, func(p *businessReadsProbe) {
			p.finished, p.started = false, base.Add(-bound-time.Millisecond)
		}, false},
	} {
		probe.mu.Lock()
		probe.finished, probe.verdict, probe.started = false, businessReadsFailed, time.Time{}
		tc.state(probe)
		probe.mu.Unlock()
		runtime.forward.readiness.running.Store(tc.running)
		got := readEntryHealth(t, entry, token)
		if !got.Live || got.BusinessReady != tc.ready || got.EntryCandidate != tc.ready {
			t.Errorf("%s: %+v, want business_ready and entry_candidate %t", tc.name, got, tc.ready)
		}
	}
}

// A single-member installation without enrollment omits storage_stalls from
// /api/v1/healthz; a cluster member includes it (GWKS-791).
func TestSingleMemberHealthzOmitsStorageStalls(t *testing.T) {
	previous := storageStallsWarning
	t.Cleanup(func() { storageStallsWarning = previous })
	storageStallsWarning = func(func() storagetier.Tier) *cluster.StorageStallsWarning {
		return &cluster.StorageStallsWarning{
			Code: messages.ErrorClusterStallsExceedTier,
			StorageStallsReport: cluster.StorageStallsReport{
				Firing:          true,
				Since:           time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC),
				OverMinutes:     3,
				WindowMinutes:   15,
				ElectionTimeout: 150 * time.Millisecond,
				LogWriteMax:     400 * time.Millisecond,
			},
			Tier:          storagetier.Standard,
			RecordedTier:  storagetier.Standard,
			Threshold:     120 * time.Millisecond,
			SuggestedTier: storagetier.SlowStorage,
			Steps:         []storagetier.Tier{storagetier.SlowStorage},
		}
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	single := &App{store: st}
	single.ha = &memberRuntime{business: single, refusals: newBusinessRefusals()}
	if ans := single.memberHealthAnswers()(t.Context()); ans.StorageStalls != nil {
		t.Fatalf("single-member healthz included storage_stalls: %+v", ans.StorageStalls)
	}
	clustered := &App{store: st}
	clustered.ha = &memberRuntime{business: clustered, bundle: &enrollmentBundle{}, refusals: newBusinessRefusals()}
	if ans := clustered.memberHealthAnswers()(t.Context()); ans.StorageStalls == nil || ans.StorageStalls.Code != messages.ErrorClusterStallsExceedTier {
		t.Fatalf("cluster-member healthz omitted storage_stalls: %+v", ans.StorageStalls)
	}
}

// On a minority or partitioned member whose database leader RPC hangs,
// authenticated GET /api/v1/healthz answers promptly using the in-memory local
// database leadership view (and bounds any fallback leader query), reporting
// live=true, business_ready=false, schedulable=false, entry_candidate=false
// well within a 4 s probe deadline (GWKS-963).
func TestMemberHealthOnMinorityMemberAnswersPromptlyWithoutQuorumRPC(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "member.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	var leaderCalls atomic.Int32
	// Simulate a hanging quorum Leader() RPC that would otherwise block until
	// the client's 4 s timeout expires.
	st.SetLocalSchedulingLeader(func(ctx context.Context) (bool, error) {
		leaderCalls.Add(1)
		<-ctx.Done()
		return false, ctx.Err()
	})
	signer, token := memberAdminSession(t, st, "minority-healthz")
	refusals, _ := newTestRefusals(time.Nanosecond)
	refusals.record(refusalNoKnownLeader)
	member, entry := memberHealthEntry(t, st, signer, refusals)

	base := time.Now()
	runtime := member.ha.(*memberRuntime)
	runtime.forward = &memberForward{readiness: &memberReadiness{
		node: func() cluster.NodeLeader {
			return cluster.NodeLeader{Known: false, NoMajority: true, Since: base.Add(-10 * time.Second)}
		},
		hold: 2 * time.Second,
		now:  func() time.Time { return base },
	}}

	// 1) With local in-memory database leadership known: zero quorum RPCs,
	// answers immediately with business_ready=false and refusal counts.
	st.SetDatabaseLocalLeadership(func() cluster.LocalLeadership {
		return cluster.LocalLeadership{Known: true, Leading: false}
	})
	start := time.Now()
	rec := requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token)
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("minority healthz = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("minority healthz took %s, want < 500ms", elapsed)
	}
	if leaderCalls.Load() != 0 {
		t.Fatalf("LocalSchedulingLeader called %d times while minority, want 0", leaderCalls.Load())
	}
	var body struct {
		Live             bool              `json:"live"`
		BusinessReady    bool              `json:"business_ready"`
		Schedulable      bool              `json:"schedulable"`
		EntryCandidate   bool              `json:"entry_candidate"`
		BusinessRefusals map[string]uint64 `json:"business_refusals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if !body.Live || body.BusinessReady || body.Schedulable || body.EntryCandidate || body.BusinessRefusals[refusalNoKnownLeader] != 1 {
		t.Fatalf("minority healthz body = %+v, want live=true business_ready=false schedulable=false entry_candidate=false refusals={no_known_leader:1}", body)
	}

	// 2) Even before nodeLost trips and without DatabaseLocalLeadership, the
	// fallback LocalSchedulingLeader probe is bounded by healthSchedulingWait
	// instead of hanging until the 4 s client deadline.
	saved := healthSchedulingWait
	t.Cleanup(func() { healthSchedulingWait = saved })
	healthSchedulingWait = 50 * time.Millisecond
	st.SetDatabaseLocalLeadership(func() cluster.LocalLeadership {
		return cluster.LocalLeadership{Known: false}
	})
	runtime.forward.readiness.node = func() cluster.NodeLeader { return cluster.NodeLeader{Known: true} }
	start = time.Now()
	rec = requestMemberEntry(entry, http.MethodGet, "/api/v1/healthz", token)
	elapsed = time.Since(start)
	if rec.Code != http.StatusOK || elapsed > time.Second {
		t.Fatalf("fallback bounded healthz = %d in %s, want 200 within 1s", rec.Code, elapsed)
	}
}

// On a closed gate whose business requests would wait in awaitTransientReopen
// (3 s), GET /api/v1/healthz reports the closed state immediately like /healthz
// and /api/v1/readyz (GWKS-963).
func TestMemberHealthDoesNotWaitForTransientGateReopen(t *testing.T) {
	now := time.Now().UTC()
	eligibility := newMaterialEligibility(func() time.Time { return now }, func(context.Context) (bool, error) { return false, nil }, time.Hour)
	refusals, _ := newTestRefusals(time.Nanosecond)
	gate := newBusinessHandlerGate()
	gate.refusals = refusals
	gate.requireMaterialEligibility()
	gate.setMaterialEligibility(eligibility)
	// Start a live background proof worker that blocks so awaitTransientReopen
	// would hold an ordinary business request for businessTransientReopenWait.
	workerCtx, cancelWorker := context.WithCancel(t.Context())
	t.Cleanup(cancelWorker)
	go eligibility.Run(workerCtx)

	start := time.Now()
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil))
	elapsed := time.Since(start)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed gate /api/v1/healthz = %d %s, want 503", rec.Code, rec.Body.String())
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("closed gate /api/v1/healthz waited %s (transient reopen), want immediate", elapsed)
	}
}
