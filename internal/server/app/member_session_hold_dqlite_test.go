//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// TestIsolatedLeaderDropsServerDialSessionAndNewLeaderReconnects reproduces the
// GWKS-830 failover path end to end: leader 1 holds a real server_dial agent
// session; leader 1 is isolated into the minority while leader 2 begins its
// leadership term and RunServerDialReconnect fails its first attempt because
// leader 1 has not dropped the session yet. Once leader 1 detects node loss
// (observeLeaderOnce -> dropIfNodeLost -> Hub.DropSessions), leader 1 releases
// the server_dial session and leader 2 reconnects within its handover retry
// window instead of waiting 30-90+ s.
func TestIsolatedLeaderDropsServerDialSessionAndNewLeaderReconnects(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_iso_sd_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	silentLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	hubs := map[uint64]*hub.Hub{
		1: hub.New(st, silentLog),
		2: hub.New(st, silentLog),
	}
	hubs[1].SetClusterMember()
	hubs[2].SetClusterMember()

	var node1 atomic.Pointer[cluster.NodeLeader]
	node1.Store(&cluster.NodeLeader{Known: true})

	c := newForwardClusterWith(t, func(m *forwardMember) {
		h := hubs[m.id]
		m.agentConnect = http.HandlerFunc(h.ServeWS)
		m.forward.sessions, m.forward.drop = h.SessionCount, h.DropSessions
		m.forward.agents = newMemberAgentRelay(m.forward, h)
		if m.id == 1 {
			m.forward.readiness = &memberReadiness{
				node: func() cluster.NodeLeader { return *node1.Load() },
				hold: 2 * time.Second,
				now:  time.Now,
			}
		}
	}, 1, 2)
	t.Cleanup(func() {
		for _, h := range hubs {
			h.StopSessions()
		}
	})
	c.lead(1)

	node, token, err := st.CreateNodePending("isolated-server-dial", agentconf.ServerDial)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if err := st.SetNodeServerDialAddress(node.UUID, ln.Addr().String()); err != nil {
		t.Fatal(err)
	}

	agentCtx, cancelAgent := context.WithCancel(context.Background())
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = agentconn.ServeServerDial(agentCtx, ln, func() *agentconn.Conn {
			return agentconn.New(agentconn.Credentials{
				NodeUUID: node.UUID, NodeToken: token, ConnectMode: agentconf.ServerDial,
			}, nil, nil, gpu.NoAccelerator{}, silentLog)
		}, nil)
	}()
	t.Cleanup(func() { cancelAgent(); _ = ln.Close(); <-agentDone })

	// Leader 1 dials and holds the server_dial session.
	if err := hubs[1].ReconnectServerDial(context.Background(), node.UUID); err != nil {
		t.Fatalf("leader 1 dial server_dial node: %v", err)
	}
	if !hubs[1].Online(node.UUID) {
		t.Fatal("leader 1 did not establish server_dial session")
	}

	// Leader 2 wins election and starts RunServerDialReconnect BEFORE leader 1
	// steps down, so leader 2's initial attempt hits the busy agent and fails.
	c.members[2].leader.Store(2)
	dialCtx, cancelDial := context.WithCancel(context.Background())
	dialDone := make(chan struct{})
	go func() {
		defer close(dialDone)
		hubs[2].RunServerDialReconnect(dialCtx, 10*time.Second, st.ServerDialNodesContext)
	}()
	t.Cleanup(func() { cancelDial(); <-dialDone })

	// Give leader 2's initial dial time to fail against the agent held by 1.
	time.Sleep(250 * time.Millisecond)
	if hubs[2].Online(node.UUID) {
		t.Fatal("leader 2 unexpectedly connected while leader 1 still held the agent")
	}

	// Leader 1 loses majority: observeLeaderOnce drops its server_dial session
	// and leader 2 reconnects promptly within one handover retry (<= 5 s + margin).
	cutAt := time.Now()
	c.members[1].leader.Store(0)
	node1.Store(&cluster.NodeLeader{Since: cutAt, NoMajority: true})

	const bound = 10 * time.Second
	deadline := cutAt.Add(bound)
	for hubs[1].Online(node.UUID) || !hubs[2].Online(node.UUID) {
		if time.Now().After(deadline) {
			t.Fatalf("server_dial failover did not complete within %s (leader1 online=%v, leader2 online=%v)",
				bound, hubs[1].Online(node.UUID), hubs[2].Online(node.UUID))
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Logf("server_dial session moved from isolated leader 1 to new leader 2 in %s", time.Since(cutAt).Round(time.Millisecond))
}

// TestIsolatedLeaderSessionHoldExpiryDropsSessionsWithoutNodeLoss verifies the
// ADR 0109 decision 1 & 2 session hold window (10 s * tier): even when a
// former leader's database node readiness does not report NoMajority (e.g. a
// stalled helper or missed role record), once its last self-leader observation
// ages past memberLeaderHold, observeLeaderOnce drops its hub sessions and
// relayed sockets and serveAgentConnect refuses new connections with 503
// no_known_leader. A follower with an equally old observation does NOT drop
// its relayed sockets.
func TestIsolatedLeaderSessionHoldExpiryDropsSessionsWithoutNodeLoss(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_hold_expiry_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	silentLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	hubs := map[uint64]*hub.Hub{
		1: hub.New(st, silentLog),
		2: hub.New(st, silentLog),
	}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		h := hubs[m.id]
		m.agentConnect = http.HandlerFunc(h.ServeWS)
		m.forward.sessions, m.forward.drop = h.SessionCount, h.DropSessions
		m.forward.agents = newMemberAgentRelay(m.forward, h)
		if m.id == 2 {
			m.forward.withoutReach = true
		}
	}, 1, 2)
	t.Cleanup(func() {
		for _, h := range hubs {
			h.StopSessions()
		}
	})
	c.lead(1)

	node1, token1, err := st.CreateNodePending("hold-expiry-direct")
	if err != nil {
		t.Fatal(err)
	}
	node2, token2, err := st.CreateNodePending("hold-expiry-follower")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var done1, done2 = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done1)
		a := agentconn.New(agentconn.Credentials{ServerURL: c.members[1].public.URL, NodeUUID: node1.UUID, NodeToken: token1, DataLane: true}, nil, nil, gpu.NoAccelerator{}, silentLog)
		_ = a.Run(ctx)
	}()
	go func() {
		defer close(done2)
		a := agentconn.New(agentconn.Credentials{ServerURL: c.members[2].public.URL, NodeUUID: node2.UUID, NodeToken: token2, DataLane: true}, nil, nil, gpu.NoAccelerator{}, silentLog)
		_ = a.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done1; <-done2 })

	waitDeadline := time.Now().Add(15 * time.Second)
	for !hubs[1].Online(node1.UUID) || !hubs[1].Online(node2.UUID) {
		if time.Now().After(waitDeadline) {
			t.Fatalf("agents did not register on leader 1 (n1=%v n2=%v)", hubs[1].Online(node1.UUID), hubs[1].Online(node2.UUID))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Age both members' observations past memberLeaderHold (10 s * tier) and
	// stop leader answers on both (simulating an isolated leader whose helper
	// never emitted NoMajority, plus a follower whose observation aged out).
	expired := time.Now().Add(-cluster.ProcessStorageTier().Stretch(memberLeaderHold) - time.Second)
	c.members[1].leader.Store(0)
	c.members[2].leader.Store(0)
	c.members[1].forward.observed.Store(&memberLeaderObservation{leader: 1, at: expired, seq: 1})
	c.members[2].forward.observed.Store(&memberLeaderObservation{leader: 1, at: expired, seq: 1})

	// Follower 2 must NOT drop its relayed connection on hold expiry.
	c.members[2].forward.observeLeaderOnce(t.Context())
	if got := c.members[2].forward.agents.relay.Count(); got != 1 {
		t.Fatalf("follower 2 relay count after expired observation = %d, want 1", got)
	}

	// Former leader 1 MUST drop its hub sessions and relay sockets and refuse
	// new agent connections with 503 no_known_leader.
	c.members[1].forward.observeLeaderOnce(t.Context())
	dropDeadline := time.Now().Add(5 * time.Second)
	for hubs[1].SessionCount() != 0 || c.members[1].forward.agents.relay.Count() != 0 {
		if time.Now().After(dropDeadline) {
			t.Fatalf("former leader 1 still held sessions after hold expiry (hub=%d relay=%d)",
				hubs[1].SessionCount(), c.members[1].forward.agents.relay.Count())
		}
		time.Sleep(20 * time.Millisecond)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, agentConnectPath+"?lane=ctrl", nil)
	if !c.members[1].forward.serveAgentConnect(rec, req) {
		t.Fatal("former leader 1 did not intercept agent connect after hold expiry")
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(proto.RefusalHeader) != refusalNoKnownLeader {
		t.Fatalf("former leader 1 agent connect after hold expiry = %d (%q), want 503 %q",
			rec.Code, rec.Header().Get(proto.RefusalHeader), refusalNoKnownLeader)
	}

	// Partition/stall heals: member 1 observes a leader again (first as a
	// follower seeing leader 2, then regaining leadership as 1).
	// observeLeaderOnce must NOT stay wedged by sessionHoldExpired: it must
	// refresh f.observed, clear sessionHoldExpired, and stop refusing agent
	// connects with 503 no_known_leader.
	for _, healedLeader := range []uint64{2, 1} {
		c.members[1].leader.Store(healedLeader)
		c.members[1].forward.observeLeaderOnce(t.Context())
		if got, known := c.members[1].forward.observedLeader(); !known || got != healedLeader {
			t.Fatalf("after heal to leader %d: observedLeader() = (%d, %v), want (%d, true)", healedLeader, got, known, healedLeader)
		}
		if c.members[1].forward.sessionHoldExpired() {
			t.Fatalf("after heal to leader %d: sessionHoldExpired() still true", healedLeader)
		}
		if c.members[1].forward.sessionsUnheld() {
			t.Fatalf("after heal to leader %d: sessionsUnheld() still true", healedLeader)
		}
		rec = httptest.NewRecorder()
		// Use lane=data so serveAgentConnect checks sessionsUnheld() and then
		// returns false (passing through to business) instead of upgrading WS.
		dataReq := httptest.NewRequest(http.MethodGet, agentConnectPath+"?lane="+proto.LaneData, nil)
		if c.members[1].forward.serveAgentConnect(rec, dataReq) {
			t.Fatalf("after heal to leader %d: serveAgentConnect still refused with %d (%q)",
				healedLeader, rec.Code, rec.Header().Get(proto.RefusalHeader))
		}
	}
}
