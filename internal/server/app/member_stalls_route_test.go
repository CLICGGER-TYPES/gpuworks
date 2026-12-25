//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The stall question crosses the member route to any member, leading or not,
// and the asker reads each answer as the handover judges it (ADR 0125
// decision 9).
func TestMembersAnswerTheStallQuestionOverTheMemberRoute(t *testing.T) {
	c := newForwardClusterWith(t, func(m *forwardMember) {
		switch m.id {
		case 2:
			m.forward.sinceStall = func() (time.Duration, bool) { return 90 * time.Second, true }
		case 3:
			m.forward.sinceStall = func() (time.Duration, bool) { return 0, false }
		}
	}, 1, 2, 3)
	c.lead(1)
	leader := c.members[1].forward
	if got, err := leader.askStalls(t.Context(), 2); err != nil || got != (cluster.PeerStalls{Stalled: true, Since: 90 * time.Second}) {
		t.Fatalf("member 2: %+v err=%v", got, err)
	}
	if got, err := leader.askStalls(t.Context(), 3); err != nil || got != (cluster.PeerStalls{}) {
		t.Fatalf("member 3: %+v err=%v", got, err)
	}
	// A follower asks another follower the same way.
	if got, err := c.members[3].forward.askStalls(t.Context(), 2); err != nil || !got.Stalled {
		t.Fatalf("member 3 asking member 2: %+v err=%v", got, err)
	}
	// Only a member the asked one admits is answered. Admission runs at the
	// handshake, so a new connection is needed: one it no longer admits
	// gets 403, read as no answer (not clean), and a caller without a
	// member certificate gets no answer at all.
	ask := func(cert tls.Certificate, to *forwardMember) (int, []byte) {
		t.Helper()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: c.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}}, Timeout: 5 * time.Second}
		resp, err := client.Get("https://" + to.route.Addr().String() + memberStallsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, body
	}
	if status, body := ask(c.members[1].cert, c.members[2]); status != http.StatusOK || string(body) != `{"stalled":true,"since_ms":90000}`+"\n" {
		t.Fatalf("an admitted member on a new connection: %d %q", status, body)
	}
	c.members[2].admit.Store(false)
	status, body := ask(c.members[1].cert, c.members[2])
	if got, err := readStallsAnswer(2, status, body); status != http.StatusForbidden || !errors.Is(err, ErrMemberUnreachable) || errors.Is(err, cluster.ErrStallsQuestionUnknown) || got != (cluster.PeerStalls{}) {
		t.Fatalf("a member that does not admit the asker: %d %+v err=%v", status, got, err)
	}
	c.members[2].admit.Store(true)
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: c.pool, ServerName: "127.0.0.1"}}, Timeout: 5 * time.Second}
	if resp, err := plain.Get("https://" + c.members[2].route.Addr().String() + memberStallsPath); err == nil {
		resp.Body.Close()
		t.Fatalf("a caller without a member certificate was answered %d", resp.StatusCode)
	}
	if _, err := leader.askStalls(t.Context(), 9); !errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("a member with no route: err=%v", err)
	}
	route := &memberRoute{}
	if _, err := route.askStalls(t.Context(), 2); !errors.Is(err, ErrMemberRouteNotReady) {
		t.Fatalf("no generation serves: err=%v", err)
	}
	route.current.Store(leader)
	if got, err := route.askStalls(t.Context(), 2); err != nil || !got.Stalled {
		t.Fatalf("through the route: %+v err=%v", got, err)
	}
	if _, err := (&memberForward{}).askStalls(t.Context(), 2); !errors.Is(err, ErrMemberRouteNotReady) {
		t.Fatalf("a forwarder with no transport: err=%v", err)
	}
}

// The answer's wire form, and how every other answer reads.
func TestStallAnswerWire(t *testing.T) {
	for _, tc := range []struct {
		since   time.Duration
		stalled bool
		body    string
	}{
		{90*time.Second + 400*time.Microsecond, true, `{"stalled":true,"since_ms":90000}` + "\n"},
		{0, false, `{"stalled":false,"since_ms":0}` + "\n"},
	} {
		f := &memberForward{sinceStall: func() (time.Duration, bool) { return tc.since, tc.stalled }}
		rec := httptest.NewRecorder()
		f.serveStalls(rec, httptest.NewRequest(http.MethodGet, memberStallsPath, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != tc.body || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("answer = %d %q %v", rec.Code, rec.Body.String(), rec.Header())
		}
		got, err := readStallsAnswer(2, http.StatusOK, rec.Body.Bytes())
		if err != nil || got.Stalled != tc.stalled || got.Since != tc.since.Truncate(time.Millisecond) {
			t.Fatalf("round trip: %+v err=%v", got, err)
		}
	}
	rec := httptest.NewRecorder()
	(&memberForward{}).serveStalls(rec, httptest.NewRequest(http.MethodPost, memberStallsPath, nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST = %d %v", rec.Code, rec.Header())
	}
	// A program that predates the question answers the route's 404.
	rec = httptest.NewRecorder()
	(&memberForward{}).serveOwn(rec, httptest.NewRequest(http.MethodGet, memberRoutePrefix+"unknown", nil))
	if _, err := readStallsAnswer(2, rec.Code, rec.Body.Bytes()); !errors.Is(err, cluster.ErrStallsQuestionUnknown) {
		t.Fatalf("404: err=%v", err)
	}
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusServiceUnavailable, memberNotReadyWire + "\n"},
		{http.StatusOK, "not json"},
		{http.StatusOK, `{"stalled":true,"since_ms":-1}`},
	} {
		if got, err := readStallsAnswer(2, tc.status, []byte(tc.body)); err == nil || errors.Is(err, cluster.ErrStallsQuestionUnknown) {
			t.Fatalf("%d %q read as %+v err=%v", tc.status, tc.body, got, err)
		}
	}
	if _, err := readStallsAnswer(2, http.StatusBadGateway, nil); !errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("502: err=%v", err)
	}
	// An unobserved member (startup or upgrade grace) serializes unobserved:true
	// and round-trips it; when observed, the key stays omitted.
	rec = httptest.NewRecorder()
	(&memberForward{stallStatus: func() cluster.PeerStalls { return cluster.PeerStalls{Unobserved: true} }}).serveStalls(rec, httptest.NewRequest(http.MethodGet, memberStallsPath, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"stalled":false,"since_ms":0,"unobserved":true}`+"\n" {
		t.Fatalf("unobserved answer = %d %q", rec.Code, rec.Body.String())
	}
	if got, err := readStallsAnswer(3, rec.Code, rec.Body.Bytes()); err != nil || !got.Unobserved || got.Stalled || got.Since != 0 {
		t.Fatalf("unobserved round trip: %+v err=%v", got, err)
	}
}

// A store without a database node of its own starts no handover.
func TestStallHandoverNeedsADatabaseNode(t *testing.T) {
	stop := (&memberRuntime{route: &memberRoute{}}).startStallHandover(t.Context(), &App{})
	stop()
}

// The question is asked during the stall it is for: the leader dials a new
// connection to a follower, and both ends hold a member list older than the
// proof window while every grant stalls, so each end's admission waits its
// patience before it admits from the list. The answer still comes within the
// question's bound. The admissions of this question's own connection are
// pinned at both ends (the leader admitting member 2, member 2 admitting
// member 1, each begun after the question): each returned while a grant
// that never answers had been in flight for at least the patience, so each
// admitted from its list after waiting on the stalled grant.
func TestTheStallQuestionIsAnsweredWhileBothEndsWaitOnStalledGrants(t *testing.T) {
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	members := []store.ClusterTransportMember{{ID: 1, KeyFingerprint: "member-1"}, {ID: 2, KeyFingerprint: "member-2"}, {ID: 3, KeyFingerprint: "member-3"}}
	aged := func(maxAge time.Duration) ([]store.ClusterTransportMember, bool) {
		if memberRouteMembershipAge()+time.Second > maxAge {
			return nil, false
		}
		return members, true
	}
	byName := func(name string) func([]store.ClusterTransportMember) string {
		return func(list []store.ClusterTransportMember) string {
			for _, m := range list {
				if m.KeyFingerprint == name {
					return name
				}
			}
			return ""
		}
	}
	// admitted records, per member, the admissions of the question's
	// connection: begun after started, for the peer the question pairs.
	type admission struct {
		inFlight  bool
		flightAge time.Duration
	}
	var (
		mu       sync.Mutex
		started  time.Time
		admitted [4][]admission
	)
	// note records one admission of member at end for peer, read after it
	// returned: whether the grant it waited on was still in flight, and for
	// how long. No grant ever answers, so one in flight is stalled.
	note := func(end uint64, peer string, begun time.Time, grants *memberRouteGrants) {
		mu.Lock()
		defer mu.Unlock()
		pair := map[uint64]string{1: "member-2", 2: "member-1"}
		if started.IsZero() || begun.Before(started) || pair[end] != peer {
			return
		}
		grants.mu.Lock()
		flight := grants.flight
		grants.mu.Unlock()
		a := admission{}
		if flight != nil {
			a.inFlight, a.flightAge = true, time.Since(flight.started)
		}
		admitted[end] = append(admitted[end], a)
	}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		grants := newMemberRouteGrants(func(ctx context.Context) ([]store.ClusterTransportMember, error) {
			select {
			case <-stall:
				return members, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		m.forward.sinceStall = func() (time.Duration, bool) { return time.Duration(m.id) * time.Minute, true }
		m.forward.mu.Lock()
		dial := m.forward.peerTLS
		m.forward.peerTLS = func(ctx context.Context, id uint64, address string) (*tls.Config, error) {
			peer, begun := fmt.Sprintf("member-%d", id), time.Now()
			if key, err := grants.memberRouteKey(ctx, aged, byName(peer)); err != nil || key == "" {
				return nil, fmt.Errorf("member session target is not live and admitted: %v", err)
			}
			note(m.id, peer, begun, grants)
			return dial(ctx, id, address)
		}
		m.forward.authorize = func(ctx context.Context, cert *x509.Certificate) error {
			begun := time.Now()
			if key, err := grants.memberRouteKey(ctx, aged, byName(cert.Subject.CommonName)); err != nil || key == "" {
				return fmt.Errorf("member session peer is not live and admitted: %v", err)
			}
			note(m.id, cert.Subject.CommonName, begun, grants)
			return nil
		}
		m.forward.mu.Unlock()
	}, 1, 2, 3)
	c.lead(1)
	ctx, cancel := context.WithTimeout(t.Context(), cluster.StallQuestionTimeout)
	defer cancel()
	mu.Lock()
	started = time.Now()
	mu.Unlock()
	got, err := c.members[1].forward.askStalls(ctx, 2)
	waited := time.Since(started)
	if err != nil || got != (cluster.PeerStalls{Stalled: true, Since: 2 * time.Minute}) {
		t.Fatalf("after %s: %+v err=%v", waited, got, err)
	}
	// How long this question waited depends on when the grant in flight at
	// each end started (the followers' probes may start one before it), so
	// what is pinned is the path each admission took, not a duration.
	mu.Lock()
	defer mu.Unlock()
	for _, end := range []uint64{1, 2} {
		if len(admitted[end]) == 0 {
			t.Fatalf("member %d admitted no connection of the question; want the question to dial a new one", end)
		}
		for _, a := range admitted[end] {
			if !a.inFlight || a.flightAge < memberRouteGrantPatience {
				t.Fatalf("member %d admitted the question's connection with %+v; want a stalled grant in flight for at least %s", end, a, memberRouteGrantPatience)
			}
		}
	}
	t.Logf("answered in %s; admissions of the question's connection: leader %+v, asked member %+v", waited, admitted[1], admitted[2])
}

// The note of a handover crosses the member route: to the member it names,
// or to every other member; one whose program does not know the note keeps
// it from nobody else.
func TestMembersTellTheNoteOfALeadershipHandover(t *testing.T) {
	const following = "at=%d event=following leader=1 leader_address=192.0.2.1:9443 term=5"
	const won = "at=%d event=state old=CANDIDATE new=LEADER term=6 id=%d address=192.0.2.%d:9443"
	changes := map[uint64]*cluster.LeaderChanges{}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		changes[m.id] = cluster.NewLeaderChangesForTest(
			fmt.Sprintf("at=%d event=state old=UNAVAILABLE new=FOLLOWER term=1 id=%d address=192.0.2.%d:9443", time.Now().UnixNano(), m.id, m.id),
			fmt.Sprintf(following, time.Now().UnixNano()))
		if m.id == 3 {
			return // an older program: the route answers 404
		}
		st, err := store.Open(memdb.DSN(t, fmt.Sprintf("handover_note_%d", m.id)), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		st.SetDatabaseHandoverNode(cluster.HandoverNode{Self: m.id, Changes: changes[m.id]})
		m.forward.answers = (&App{store: st}).memberAnswerer
	}, 1, 2, 3)
	c.lead(1)
	route := &memberRoute{}
	note := []byte(`{"member":1,"term":5,"code":"CLUSTER_LEADERSHIP_HANDED_OVER"}`)
	if err := route.tellHandover(t.Context(), 2, note); !errors.Is(err, ErrMemberRouteNotReady) {
		t.Fatalf("no generation serves: err=%v", err)
	}
	route.current.Store(c.members[1].forward)
	if err := route.tellHandover(t.Context(), 0, note); !errors.Is(err, ErrMemberAskNotFound) {
		t.Fatalf("to all, one of them an older program: err=%v", err)
	}
	changes[2].RecordForTest(fmt.Sprintf("at=%d event=election_start reason=transfer_requested term=5 from=1", time.Now().UnixNano()), fmt.Sprintf(won, time.Now().UnixNano(), 2, 2))
	if got, ok := changes[2].Current(); !ok || got.Code != messages.ErrorClusterLeadershipHandedOver || got.From != "192.0.2.1" || got.To != "192.0.2.2" {
		t.Fatalf("member 2 leads because of %+v ok=%v", got, ok)
	}
	if err := route.tellHandover(t.Context(), 2, note); err != nil {
		t.Fatalf("to member 2: %v", err)
	}
	if err := route.tellHandover(t.Context(), 2, []byte("not json")); !errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("a note that cannot be read: err=%v", err)
	}
	if err := route.tellHandover(t.Context(), 9, note); !errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("a member with no route: err=%v", err)
	}
	if (&App{}).memberAnswerer(cluster.HandoverNoteName) != nil {
		t.Fatal("a store without a cluster node takes notes")
	}
}
