//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestMemberForwardLeadershipLossClosesOpenEventStreams(t *testing.T) {
	var leader atomic.Uint64
	leader.Store(1)
	var observeErr atomic.Bool
	forward := newMemberForward(nil, newBusinessRefusals(), func(context.Context) (uint64, error) {
		if observeErr.Load() {
			return 0, errors.New("leader query failed")
		}
		return leader.Load(), nil
	}, nil, nil)
	forward.SetMemberIdentity(1, nil)

	var streams eventStreamLeadership
	forward.onLeaderLost = streams.notifyLost
	serving := func() bool {
		cur, known := forward.observedLeader()
		return known && cur == forward.memberID()
	}

	st, err := store.Open(t.TempDir()+"/events.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("member-events-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	router := api.Router(api.Deps{
		Store:      st,
		Bus:        st.Bus,
		AuthSigner: signer,
		Health: api.HealthHooks{
			WatchLeaderStream: func() (<-chan struct{}, bool) { return streams.watch(serving) },
		},
	})
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"gpuworks-test-password-2026"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("login status=%d cookies=%d body=%s", loginRec.Code, len(loginRec.Result().Cookies()), loginRec.Body.String())
	}
	cookie := loginRec.Result().Cookies()[0]

	srv := httptest.NewServer(router)
	defer srv.Close()

	openAndReadPriming := func(t *testing.T) (*http.Response, *bufio.Reader) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/events", nil)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		reader := bufio.NewReader(resp.Body)
		priming := "event: node\ndata: {\"reason\":\"connected\"}\n\nevent: ping\ndata: {}\n\n"
		buf := make([]byte, len(priming))
		if _, err := io.ReadFull(reader, buf); err != nil || string(buf) != priming {
			t.Fatalf("priming = %q (err %v), want %q", buf, err, priming)
		}
		return resp, reader
	}

	assertEndedByLeaderChange := func(t *testing.T, reader *bufio.Reader) {
		t.Helper()
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("read closing frame: %v", err)
		}
		const prefix = "event: end\ndata: "
		if !strings.HasPrefix(string(rest), prefix) {
			t.Fatalf("closing frame = %q, want prefix %q", string(rest), prefix)
		}
		payload := strings.TrimSuffix(strings.TrimPrefix(string(rest), prefix), "\n\n")
		var end struct {
			Code  string `json:"code"`
			Retry bool   `json:"retry"`
		}
		if err := json.Unmarshal([]byte(payload), &end); err != nil {
			t.Fatalf("decode end payload %q: %v", payload, err)
		}
		if end.Code != messages.ErrorClusterLeaderChanging || !end.Retry {
			t.Fatalf("end = %+v, want code=%s retry=true", end, messages.ErrorClusterLeaderChanging)
		}
	}

	// Case 1: leadership transfers from member 1 to member 2.
	forward.observeLeaderOnce(t.Context())
	resp, reader := openAndReadPriming(t)
	leader.Store(2)
	forward.observeLeaderOnce(t.Context())
	assertEndedByLeaderChange(t, reader)
	_ = resp.Body.Close()

	// Case 2: member 1 regains leadership, then leader observation ages out
	// (simulating CPU starvation / lost quorum where observe returns errors).
	leader.Store(1)
	forward.observeLeaderOnce(t.Context())
	resp2, reader2 := openAndReadPriming(t)
	forward.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now().Add(-time.Minute), seq: 99})
	observeErr.Store(true)
	forward.observeLeaderOnce(t.Context())
	assertEndedByLeaderChange(t, reader2)
	_ = resp2.Body.Close()
}

func TestServesLeaderEventStreamRefusesDuringQuorumLoss(t *testing.T) {
	now := time.Now()
	var nodeLeader atomic.Pointer[cluster.NodeLeader]
	nodeLeader.Store(&cluster.NodeLeader{Known: true, Since: now})

	forward := newMemberForward(nil, newBusinessRefusals(), func(context.Context) (uint64, error) {
		return 1, nil
	}, nil, nil)
	forward.SetMemberIdentity(1, nil)
	forward.mu.Lock()
	forward.server = &http.Server{}
	forward.peerTLS = func(context.Context, uint64, string) (*tls.Config, error) { return nil, nil }
	forward.mu.Unlock()
	forward.readiness = &memberReadiness{
		node: func() cluster.NodeLeader { return *nodeLeader.Load() },
		hold: 2 * time.Second,
		now:  func() time.Time { return now },
	}
	forward.observeLeaderOnce(t.Context())

	a := &App{}
	a.eventForward.Store(forward)
	if !a.servesLeaderEventStream() {
		t.Fatal("servesLeaderEventStream = false while leader with healthy quorum, want true")
	}

	// Simulate quorum loss while observedLeader() still caches (self, true):
	// servesLeaderEventStream must immediately return false so new /api/v1/events
	// requests are refused pre-open with 503 CLUSTER_LEADER_CHANGING.
	nodeLeader.Store(&cluster.NodeLeader{Known: false, Since: now.Add(-5 * time.Second)})
	if a.servesLeaderEventStream() {
		t.Fatal("servesLeaderEventStream = true while readinessNodeLost, want false")
	}

	st, err := store.Open(t.TempDir()+"/events-quorum-loss.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("member-events-quorum-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	router := api.Router(api.Deps{
		Store:      st,
		Bus:        st.Bus,
		AuthSigner: signer,
		Health: api.HealthHooks{
			WatchLeaderStream: func() (<-chan struct{}, bool) { return a.eventStreams.watch(a.servesLeaderEventStream) },
		},
	})
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"gpuworks-test-password-2026"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}

	evRec := httptest.NewRecorder()
	evReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	evReq.AddCookie(loginRec.Result().Cookies()[0])
	router.ServeHTTP(evRec, evReq)
	if evRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /api/v1/events status = %d, want 503 (body=%s)", evRec.Code, evRec.Body.String())
	}
	if got := evRec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	var body struct {
		Code  string `json:"code"`
		Retry bool   `json:"retry"`
	}
	if err := json.Unmarshal(evRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode refusal %q: %v", evRec.Body.String(), err)
	}
	if body.Code != messages.ErrorClusterLeaderChanging || !body.Retry {
		t.Fatalf("refusal = %+v, want code=%s retry=true", body, messages.ErrorClusterLeaderChanging)
	}
}

func TestMemberForwardAcquiringLeadershipTriggersSessionObservationStart(t *testing.T) {
	now := time.Now()
	var leader atomic.Uint64
	leader.Store(2)
	var observeErr atomic.Bool
	var nodeLeader atomic.Pointer[cluster.NodeLeader]
	nodeLeader.Store(&cluster.NodeLeader{Known: true, Since: now})

	forward := newMemberForward(nil, newBusinessRefusals(), func(context.Context) (uint64, error) {
		if observeErr.Load() {
			return 0, errors.New("leader query failed")
		}
		return leader.Load(), nil
	}, nil, nil)
	forward.SetMemberIdentity(1, nil)
	forward.readiness = &memberReadiness{
		node: func() cluster.NodeLeader { return *nodeLeader.Load() },
		hold: 2 * time.Second,
		now:  func() time.Time { return now },
	}
	var became atomic.Int32
	forward.onBecameLeader = func() { became.Add(1) }

	// Observing another leader does not trigger onBecameLeader.
	forward.observeLeaderOnce(t.Context())
	if got := became.Load(); got != 0 {
		t.Fatalf("became = %d while follower, want 0", got)
	}

	// Transitioning from follower -> leader fires onBecameLeader once; steady-state
	// 500 ms leader polls must never re-fire it.
	leader.Store(1)
	forward.observeLeaderOnce(t.Context())
	forward.observeLeaderOnce(t.Context())
	if got := became.Load(); got != 1 {
		t.Fatalf("became = %d across repeated leader polls, want 1", got)
	}

	// A single transient observe error while the leader observation is still fresh
	// (no quorum loss, no observation expiry) must not spuriously trigger a new
	// observation window on the next successful poll.
	observeErr.Store(true)
	forward.observeLeaderOnce(t.Context())
	observeErr.Store(false)
	forward.observeLeaderOnce(t.Context())
	if got := became.Load(); got != 1 {
		t.Fatalf("became = %d after brief transient observe error, want 1", got)
	}

	// Losing leadership to another member and regaining it fires onBecameLeader again.
	leader.Store(2)
	forward.observeLeaderOnce(t.Context())
	leader.Store(1)
	forward.observeLeaderOnce(t.Context())
	forward.observeLeaderOnce(t.Context())
	if got := became.Load(); got != 2 {
		t.Fatalf("became = %d after re-acquiring leadership from another leader, want 2", got)
	}

	// Same-leader re-election after observation expiry must trigger onBecameLeader
	// once, and subsequent steady-state polls must stay quiet.
	forward.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now().Add(-time.Minute), seq: 99})
	observeErr.Store(true)
	forward.observeLeaderOnce(t.Context())
	observeErr.Store(false)
	forward.observeLeaderOnce(t.Context())
	forward.observeLeaderOnce(t.Context())
	if got := became.Load(); got != 3 {
		t.Fatalf("became = %d after same-leader re-election following observation expiry, want 3", got)
	}

	// Same-leader re-election after quorum loss (readinessNodeLost) must trigger
	// onBecameLeader once, and subsequent steady-state polls must stay quiet.
	nodeLeader.Store(&cluster.NodeLeader{Known: false, Since: now.Add(-5 * time.Second)})
	forward.observeLeaderOnce(t.Context())
	nodeLeader.Store(&cluster.NodeLeader{Known: true, Since: now})
	forward.observeLeaderOnce(t.Context())
	forward.observeLeaderOnce(t.Context())
	if got := became.Load(); got != 4 {
		t.Fatalf("became = %d after same-leader re-election following quorum loss, want 4", got)
	}
}
