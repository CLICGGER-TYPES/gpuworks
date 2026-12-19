//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"
	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The member-route scenario of GWKS-770 (soak S02), through the real
// components: three members, member 1 leading; each member serves a hub of its
// own over one store and routes agents as in production (memberAgentRelay for
// the control connection, proxyTo for the data lane, over the mutual-TLS
// member route). The entry in front of them hands the agent's control
// connection to member 3 and its data lane to member 2 (it places each
// connection on its own). Member 2's route to the leader goes through
// cutProxy, a userspace relay, so the cut is one of two kinds the relay can
// make (see its methods):
//
//   - a stall (setCut): the relay keeps acknowledging and draining, drops the
//     bytes. The leader's leg to member 2 is then answering (ADR 0110 decision
//     10 item 6: the peer's kernel acknowledges within 1.5 s), so the forwarded
//     lane is judged alive and stays current;
//   - a reset (reset): the relay tears the connections down, so the lane ends
//     at the leader at once.
//
// The leader's check on a leg that really drops packets (no acknowledgement
// from the peer's kernel) is on real TCP in the hub's netns tests.
//
// These tests pin that behaviour. The ADR text they rely on is decision 10
// item 6 of ADR 0110, proposed (GWKS-770) and on master in
// docs/adr/0110-session-migration.md; it is not accepted yet.

// laneCut is the cluster and the entry after the agent's data lane is on
// member 2 and the leader has it current.
type laneCut struct {
	leader   *hub.Hub
	node     string
	cut      *cutProxy
	engine   string
	release  chan struct{}
	dataTo   atomic.Pointer[httputil.ReverseProxy]
	member3  *httputil.ReverseProxy
	dataHits atomic.Int64
	once     sync.Once
}

// finish lets the retiring engine end its response (its second part).
func (lc *laneCut) finish() { lc.once.Do(func() { close(lc.release) }) }

// moveDataLaneToMember3 makes the entry place the agent's next data lane on
// member 3.
func (lc *laneCut) moveDataLaneToMember3() { lc.dataTo.Store(lc.member3) }

// open starts a tunnel request on the node and reads its first part; the
// reader then gets the second part once finish is called.
func (lc *laneCut) open(within time.Duration) (net.Conn, *bufio.Reader, error) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	conn, err := lc.leader.OpenTunnel(ctx, lc.node, lc.engine)
	if err != nil {
		return nil, nil, err
	}
	if _, err := io.WriteString(conn, "request\n"); err != nil {
		return nil, nil, err
	}
	r := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(within))
	if line, err := r.ReadString('\n'); err != nil || line != "part1\n" {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("first part = %q, %w", line, err)
	}
	return conn, r, nil
}

// startLaneCut builds the scenario and returns once the node's data lane is
// attached to the leader through member 2.
func startLaneCut(t *testing.T) *laneCut {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_lane_cut_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hubs := map[uint64]*hub.Hub{}
	for _, id := range []uint64{1, 2, 3} {
		hubs[id] = hub.New(st, slog.Default())
	}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		h := hubs[m.id]
		m.agentConnect = http.HandlerFunc(h.ServeWS)
		m.forward.sessions, m.forward.drop = h.SessionCount, h.DropSessions
		m.forward.agents = newMemberAgentRelay(m.forward, h)
		// No verdict on member 2's route: member 2 does not close its own
		// connections, so the lane's end, when there is one, comes from the
		// route or the leader's check alone.
		m.forward.withoutReach = true
	}, 1, 2, 3)
	t.Cleanup(func() {
		for _, h := range hubs {
			h.StopSessions()
		}
	})
	lc := &laneCut{leader: hubs[1], cut: newCutProxy(t, c.members[1].route.Addr().String())}
	c.members[2].forward.SetMemberRoute(1, lc.cut.addr())
	c.lead(1)

	proxyTo := func(m *forwardMember) *httputil.ReverseProxy {
		target, err := url.Parse(m.public.URL)
		if err != nil {
			t.Fatal(err)
		}
		return httputil.NewSingleHostReverseProxy(target)
	}
	ctrlTo := proxyTo(c.members[3])
	lc.member3 = proxyTo(c.members[3])
	lc.dataTo.Store(proxyTo(c.members[2]))
	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("lane") == "data" {
			lc.dataHits.Add(1)
			lc.dataTo.Load().ServeHTTP(w, r)
			return
		}
		ctrlTo.ServeHTTP(w, r)
	}))
	t.Cleanup(entry.Close)

	node, token, err := st.CreateNodePending("lane-cut")
	if err != nil {
		t.Fatal(err)
	}
	lc.node = node.UUID
	set := agentconn.NewRetiringLanes(slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a := agentconn.New(agentconn.Credentials{ServerURL: entry.URL, NodeUUID: node.UUID, NodeToken: token, DataLane: true}, nil, nil, gpu.NoAccelerator{}, slog.Default())
			a.SetRetiringLanes(set)
			_ = a.Run(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done; set.Close() })
	deadline := time.Now().Add(15 * time.Second)
	for lc.leader.DataLaneState(node.UUID) != "attached" {
		if time.Now().After(deadline) {
			t.Fatalf("no data lane on the leader (state %s)", lc.leader.DataLaneState(node.UUID))
		}
		time.Sleep(20 * time.Millisecond)
	}
	lc.engine, lc.release = retireEngine(t)
	t.Cleanup(lc.finish)
	return lc
}

// A reset of member 2's route ends the forwarded lane at the leader, and the
// agent's next lane (placed on member 3) serves the requests again.
//
// Expectation changed by GWKS-770 (see the commit that introduced it): this
// test used to cut the route with a stall and expect the leader's check to end
// the lane within its 4 s bound. A stall through this relay is answering under
// ADR 0110 decision 10 item 6, so a reset is the only kind of cut the relay can
// make that ends the lane here.
//
//	make test-dqlite-engine DQLITE_ENGINE_PKGS=./internal/server/app GO_TEST_FLAGS='-run ^TestAResetMemberRouteEndsOnlyTheDataLanesItForwards$'
func TestAResetMemberRouteEndsOnlyTheDataLanesItForwards(t *testing.T) {
	lc := startLaneCut(t)
	inFlight, inFlightIn, err := lc.open(10 * time.Second)
	if err != nil {
		t.Fatalf("a request before the cut: %v", err)
	}

	// Point the entry at member 3 before tearing member 2's leg down: moving
	// the entry only directs future dials and leaves the open data lane on
	// member 2 untouched. Doing it after reset raced with the agent's immediate
	// zero-backoff redial, which could land back on member 2's cut proxy
	// (blackholed by setCut(true) because withoutReach is set) and stall its
	// 15s WebSocket dial past hub.dataLaneReattachWait (GWKS-1120).
	lc.moveDataLaneToMember3()
	lc.cut.setCut(true)
	lc.cut.reset()
	cutAt := time.Now()

	// The stream in flight on the reset lane fails with the retryable error as
	// soon as the leader sees the lane end. The bound is generous for a loaded
	// machine; a failure near it means the lane was not ended by the reset.
	const bound = 4 * time.Second
	const slack = 4 * time.Second
	_ = inFlight.SetReadDeadline(cutAt.Add(bound + slack))
	if line, err := inFlightIn.ReadString('\n'); err == nil {
		t.Fatalf("the stream on the reset lane answered %q", line)
	} else if !errors.Is(err, hub.ErrDataLaneUnavailable) {
		t.Fatalf("the stream on the reset lane failed with %v after %s, want ErrDataLaneUnavailable within %s", err, time.Since(cutAt).Round(time.Millisecond), bound+slack)
	}
	failedAfter := time.Since(cutAt)

	next, nextIn, err := lc.open(10 * time.Second)
	if err != nil {
		t.Fatalf("a request after the reset: %v", err)
	}
	recovered := time.Since(cutAt)
	t.Logf("reset lane failed after %s; a request was answered again %s after the reset", failedAfter.Round(time.Millisecond), recovered.Round(time.Millisecond))
	if recovered > bound+slack+5*time.Second {
		t.Fatalf("requests on the leader recovered %s after the reset", recovered)
	}
	lc.finish()
	_ = next.SetReadDeadline(time.Now().Add(10 * time.Second))
	if line, err := nextIn.ReadString('\n'); err != nil || line != "part2\n" {
		t.Fatalf("second part after recovery = %q, %v", line, err)
	}
	_ = next.Close()
	_ = inFlight.Close()

	// The session went on: only its lane was replaced.
	if !lc.leader.Online(lc.node) {
		t.Fatalf("the agent's session on the leader did not go on")
	}
	if n := lc.leader.CtrlDataPlaneStreamCount(lc.node); n != 0 {
		t.Fatalf("the leader carried %d data-plane streams on ctrl", n)
	}
}

// A stalled member-route leg stays answering, so the forwarded lane stays
// current for longer than the old 4 s check bound, and the agent does not
// redial it. This pins ADR 0110 decision 10 item 6 (proposed): with the relay
// stalled the peer's kernel still acknowledges within 1.5 s, which the leader's
// check reads as answering, so no lane_dead close follows.
//
// The check that would close a lane on a leg that really drops packets is the
// hub's netns test (TestARelayedLaneOnAStalledAgentLinkIsJudgedByItsLegToTheForwardingMember),
// which runs on real TCP.
//
//	make test-dqlite-engine DQLITE_ENGINE_PKGS=./internal/server/app GO_TEST_FLAGS='-run ^TestAStalledMemberRouteStaysAnsweringAndItsLaneStaysCurrent$'
func TestAStalledMemberRouteStaysAnsweringAndItsLaneStaysCurrent(t *testing.T) {
	lc := startLaneCut(t)
	inFlight, inFlightIn, err := lc.open(10 * time.Second)
	if err != nil {
		t.Fatalf("a request before the stall: %v", err)
	}
	t.Cleanup(func() { _ = inFlight.Close() })
	hitsBefore := lc.dataHits.Load()

	lc.cut.setCut(true) // stall: the relay keeps acknowledging and drops the bytes
	const window = 9 * time.Second
	_ = inFlight.SetReadDeadline(time.Now().Add(window))
	if line, err := inFlightIn.ReadString('\n'); err == nil {
		t.Fatalf("the stream on the stalled lane answered %q", line)
	} else if !errors.Is(err, yamux.ErrTimeout) {
		t.Fatalf("the stream on the stalled lane ended with %v within %s; a leg that is answering must leave it open", err, window)
	}
	if state := lc.leader.DataLaneState(lc.node); state != "attached" {
		t.Fatalf("the data lane is %s after %s of stall, want attached", state, window)
	}
	if n := lc.dataHits.Load() - hitsBefore; n != 0 {
		t.Fatalf("the agent redialed its data lane %d times during the stall, want none", n)
	}
}
