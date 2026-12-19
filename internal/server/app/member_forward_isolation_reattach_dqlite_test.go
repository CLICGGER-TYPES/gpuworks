//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// TestIsolatedFormerLeaderForwardedDataLaneReattachesToNewLeader reproduces the
// GWKS-921 forwarded-lane stall: an agent dials a follower (VIP holder) whose
// AgentRelay relays ctrl to the leader and whose proxyTo forwards the data lane
// to the leader over the member route. When the member route to the old leader
// is blackholed (no TCP FIN/RST) and the majority elects a new leader before
// probeLeaderRoute finishes judging the old route down, probeLeaderRoute moves
// on to the new leader; formerLeaderWatcher must keep probing the former leader
// while forwarded connections remain open and close them once unreachable so
// the agent reattaches its data lane on the new leader within seconds instead
// of waiting ~40 s for yamux keepalive.
func TestIsolatedFormerLeaderForwardedDataLaneReattachesToNewLeader(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_iso_fwd_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hubs := map[uint64]*hub.Hub{
		1: hub.New(st, slog.Default()),
		2: hub.New(st, slog.Default()),
	}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		h := hubs[m.id]
		m.agentConnect = http.HandlerFunc(h.ServeWS)
		m.forward.sessions, m.forward.drop = h.SessionCount, h.DropSessions
		m.forward.agents = newMemberAgentRelay(m.forward, h)
	}, 1, 2)
	t.Cleanup(func() {
		for _, h := range hubs {
			h.StopSessions()
		}
	})

	cut := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[2].forward.SetMemberRoute(1, cut.addr())
	c.lead(1)

	node, token, err := st.CreateNodePending("isolated-fwd")
	if err != nil {
		t.Fatal(err)
	}
	set := agentconn.NewRetiringLanes(slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a := agentconn.New(agentconn.Credentials{
				ServerURL: c.members[2].public.URL,
				NodeUUID:  node.UUID,
				NodeToken: token,
				DataLane:  true,
			}, nil, nil, gpu.NoAccelerator{}, slog.Default())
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
	for hubs[1].DataLaneState(node.UUID) != "attached" {
		if time.Now().After(deadline) {
			t.Fatalf("no data lane attached on leader 1 (state %s)", hubs[1].DataLaneState(node.UUID))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Cut member 2 <-> member 1 silently (no TCP reset), then elect member 2
	// immediately before probeLeaderRoute could judge member 1 down. Member 1
	// observes no leader (0), matching an isolated minority database node.
	cut.setCut(true)
	cutAt := time.Now()
	c.members[1].leader.Store(0)
	c.members[2].leader.Store(2)

	// Wait for the agent's ctrl session to register on new leader 2, then
	// assert the data lane reattaches well under the ~40 s yamux keepalive.
	const reattachBound = 12 * time.Second
	attachDeadline := cutAt.Add(reattachBound)
	for hubs[2].DataLaneState(node.UUID) != "attached" {
		if time.Now().After(attachDeadline) {
			t.Fatalf("data lane did not reattach on new leader 2 within %s (online=%v state=%s)",
				reattachBound, hubs[2].Online(node.UUID), hubs[2].DataLaneState(node.UUID))
		}
		time.Sleep(25 * time.Millisecond)
	}
	elapsed := time.Since(cutAt)
	t.Logf("forwarded data lane reattached on new leader 2 in %s", elapsed.Round(time.Millisecond))

	engine, release := retireEngine(t)
	close(release)
	openCtx, openCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer openCancel()
	conn, err := hubs[2].OpenTunnel(openCtx, node.UUID, engine)
	if err != nil {
		t.Fatalf("open tunnel on new leader 2: %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "request\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := r.ReadString('\n'); err != nil || line != "part1\n" {
		t.Fatalf("tunnel reply on new leader 2 = %q, %v", line, err)
	}
	if n := hubs[2].CtrlDataPlaneStreamCount(node.UUID); n != 0 {
		t.Fatalf("new leader 2 carried %d data-plane streams on ctrl", n)
	}
}

// TestIsolatedLeaderNodeLossDropsDirectSessionsAndAgentReattachesToNewLeader
// reproduces the GWKS-921 direct-connection stall: when an agent's control
// connection and data lane are directly on the leader (e.g. the leader held
// the VIP before the cut) and the leader is isolated from the majority on
// member ports (agent <-> leader stays uncut), losing majority must immediately
// drop the old leader's hub sessions (as leader_changed, retiring data lanes so
// in-flight streams finish) and its relayed agent control sockets so the agent
// reconnects to the new leader through the entry within seconds instead of
// staying attached to the isolated leader until proof expiry (~76 s).
func TestIsolatedLeaderNodeLossDropsDirectSessionsAndAgentReattachesToNewLeader(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_iso_direct_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hubs := map[uint64]*hub.Hub{
		1: hub.New(st, slog.Default()),
		2: hub.New(st, slog.Default()),
	}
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

	proxyFor := func(m *forwardMember) *httputil.ReverseProxy {
		target, err := url.Parse(m.public.URL)
		if err != nil {
			t.Fatal(err)
		}
		return httputil.NewSingleHostReverseProxy(target)
	}
	var vip atomic.Pointer[httputil.ReverseProxy]
	vip.Store(proxyFor(c.members[1]))
	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vip.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(entry.Close)

	node, token, err := st.CreateNodePending("isolated-direct")
	if err != nil {
		t.Fatal(err)
	}
	set := agentconn.NewRetiringLanes(slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a := agentconn.New(agentconn.Credentials{
				ServerURL: entry.URL,
				NodeUUID:  node.UUID,
				NodeToken: token,
				DataLane:  true,
			}, nil, nil, gpu.NoAccelerator{}, slog.Default())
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
	for hubs[1].DataLaneState(node.UUID) != "attached" {
		if time.Now().After(deadline) {
			t.Fatalf("no data lane attached on leader 1 (state %s)", hubs[1].DataLaneState(node.UUID))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := c.members[1].forward.agents.relay.Count(); got != 1 {
		t.Fatalf("leader 1 relay count = %d, want 1", got)
	}

	// Open an in-flight inference stream on leader 1 before isolation to verify
	// that Hub.DropSessions retires the data lane before AgentRelay.DropAll.
	engine, release := retireEngine(t)
	openCtx, openCancel := context.WithTimeout(context.Background(), 5*time.Second)
	slow, err := hubs[1].OpenTunnel(openCtx, node.UUID, engine)
	openCancel()
	if err != nil {
		t.Fatalf("open in-flight tunnel on leader 1: %v", err)
	}
	if _, err := io.WriteString(slow, "request\n"); err != nil {
		t.Fatal(err)
	}
	slowIn := bufio.NewReader(slow)
	_ = slow.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := slowIn.ReadString('\n'); err != nil || line != "part1\n" {
		t.Fatalf("first part on leader 1 = %q, %v", line, err)
	}

	// Isolate member 1 (lost majority; agent <-> member 1 remains uncut), move
	// the VIP to member 2, and elect member 2. Member 1's own observation
	// returns no leader (0), matching an isolated database node.
	c.members[1].leader.Store(0)
	node1.Store(&cluster.NodeLeader{Since: time.Now(), NoMajority: true})
	vip.Store(proxyFor(c.members[2]))
	c.members[2].leader.Store(2)
	cutAt := time.Now()

	const reattachBound = 8 * time.Second
	attachDeadline := cutAt.Add(reattachBound)
	for hubs[2].DataLaneState(node.UUID) != "attached" || hubs[1].Online(node.UUID) || c.members[1].forward.agents.relay.Count() != 0 {
		if time.Now().After(attachDeadline) {
			t.Fatalf("isolation recovery did not complete within %s (leader1 online=%v relay=%d; leader2 online=%v state=%s)",
				reattachBound, hubs[1].Online(node.UUID), c.members[1].forward.agents.relay.Count(),
				hubs[2].Online(node.UUID), hubs[2].DataLaneState(node.UUID))
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Logf("direct session moved from isolated leader 1 to new leader 2 in %s", time.Since(cutAt).Round(time.Millisecond))

	// In-flight stream on the retiring lane finishes cleanly.
	close(release)
	_ = slow.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := slowIn.ReadString('\n'); err != nil || line != "part2\n" {
		t.Fatalf("second part on retired lane = %q, %v", line, err)
	}
	if _, err := slowIn.ReadString('\n'); !errors.Is(err, io.EOF) {
		t.Fatalf("end of retired lane = %v, want EOF", err)
	}
	_ = slow.Close()

	// New traffic flows over member 2's data lane.
	openCtx2, openCancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer openCancel2()
	next, err := hubs[2].OpenTunnel(openCtx2, node.UUID, engine)
	if err != nil {
		t.Fatalf("open tunnel on new leader 2: %v", err)
	}
	defer next.Close()
	if _, err := io.WriteString(next, "request\n"); err != nil {
		t.Fatal(err)
	}
	nextIn := bufio.NewReader(next)
	_ = next.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := nextIn.ReadString('\n'); err != nil || line != "part1\n" {
		t.Fatalf("tunnel reply on new leader 2 = %q, %v", line, err)
	}
	if n := hubs[2].CtrlDataPlaneStreamCount(node.UUID); n != 0 {
		t.Fatalf("new leader 2 carried %d data-plane streams on ctrl", n)
	}
}

// TestFollowerNodeLossDoesNotPrematurelyDropRelayedSessions ensures that a
// follower whose database node briefly knows no leader past hold (e.g. during a
// split-vote election) does not drop its relayed agent connections in
// observeLeaderOnce; those remain governed by probeLeaderRoute and
// memberReachDropAfter.
func TestFollowerNodeLossDoesNotPrematurelyDropRelayedSessions(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_follower_nodeloss_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hubs := map[uint64]*hub.Hub{
		1: hub.New(st, slog.Default()),
		2: hub.New(st, slog.Default()),
	}
	var node2 atomic.Pointer[cluster.NodeLeader]
	node2.Store(&cluster.NodeLeader{Known: true})

	c := newForwardClusterWith(t, func(m *forwardMember) {
		h := hubs[m.id]
		m.agentConnect = http.HandlerFunc(h.ServeWS)
		m.forward.sessions, m.forward.drop = h.SessionCount, h.DropSessions
		m.forward.agents = newMemberAgentRelay(m.forward, h)
		if m.id == 2 {
			m.forward.readiness = &memberReadiness{
				node: func() cluster.NodeLeader { return *node2.Load() },
				hold: 2 * time.Second,
				now:  time.Now,
			}
			m.forward.withoutReach = true
		}
	}, 1, 2)
	t.Cleanup(func() {
		for _, h := range hubs {
			h.StopSessions()
		}
	})
	c.lead(1)

	node, token, err := st.CreateNodePending("follower-nodeloss")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a := agentconn.New(agentconn.Credentials{
			ServerURL: c.members[2].public.URL,
			NodeUUID:  node.UUID,
			NodeToken: token,
			DataLane:  true,
		}, nil, nil, gpu.NoAccelerator{}, slog.Default())
		_ = a.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	deadline := time.Now().Add(15 * time.Second)
	for hubs[1].DataLaneState(node.UUID) != "attached" {
		if time.Now().After(deadline) {
			t.Fatalf("no data lane attached on leader 1 (state %s)", hubs[1].DataLaneState(node.UUID))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Simulate follower 2 knowing no leader past hold while member 1 was its
	// last observed leader. observeLeaderOnce must not drop member 2's relay.
	node2.Store(&cluster.NodeLeader{Since: time.Now().Add(-3 * time.Second)})
	c.members[2].forward.observeLeaderOnce(t.Context())
	if got := c.members[2].forward.agents.relay.Count(); got != 1 {
		t.Fatalf("follower 2 relay count after node loss = %d, want 1", got)
	}
}

// TestIsolatedFormerLeaderForwardedDataLaneReattachesToThirdMemberLeader covers
// the 3-member case where the VIP-holding follower (member 2) stays a follower
// when member 1 is isolated and member 3 is elected: member 2's
// probeLeaderRoute switches from member 1 to member 3 while formerLeaderWatcher
// probes member 1, closes the blackholed forwarded data lane, and the agent
// reattaches its data lane through member 2 to member 3.
func TestIsolatedFormerLeaderForwardedDataLaneReattachesToThirdMemberLeader(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_iso_fwd3_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hubs := map[uint64]*hub.Hub{
		1: hub.New(st, slog.Default()),
		2: hub.New(st, slog.Default()),
		3: hub.New(st, slog.Default()),
	}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		h := hubs[m.id]
		m.agentConnect = http.HandlerFunc(h.ServeWS)
		m.forward.sessions, m.forward.drop = h.SessionCount, h.DropSessions
		m.forward.agents = newMemberAgentRelay(m.forward, h)
	}, 1, 2, 3)
	t.Cleanup(func() {
		for _, h := range hubs {
			h.StopSessions()
		}
	})

	cut := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[2].forward.SetMemberRoute(1, cut.addr())
	c.lead(1)

	node, token, err := st.CreateNodePending("isolated-fwd-3")
	if err != nil {
		t.Fatal(err)
	}
	set := agentconn.NewRetiringLanes(slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a := agentconn.New(agentconn.Credentials{
				ServerURL: c.members[2].public.URL,
				NodeUUID:  node.UUID,
				NodeToken: token,
				DataLane:  true,
			}, nil, nil, gpu.NoAccelerator{}, slog.Default())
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
	for hubs[1].DataLaneState(node.UUID) != "attached" {
		if time.Now().After(deadline) {
			t.Fatalf("no data lane attached on leader 1 (state %s)", hubs[1].DataLaneState(node.UUID))
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Cut member 2 <-> member 1 silently and elect member 3 as the new leader.
	cut.setCut(true)
	cutAt := time.Now()
	c.members[1].leader.Store(0)
	c.members[2].leader.Store(3)
	c.members[3].leader.Store(3)

	const reattachBound = 12 * time.Second
	attachDeadline := cutAt.Add(reattachBound)
	for hubs[3].DataLaneState(node.UUID) != "attached" {
		if time.Now().After(attachDeadline) {
			t.Fatalf("data lane did not reattach on new leader 3 within %s (online=%v state=%s)",
				reattachBound, hubs[3].Online(node.UUID), hubs[3].DataLaneState(node.UUID))
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Logf("3-member forwarded data lane reattached on new leader 3 in %s", time.Since(cutAt).Round(time.Millisecond))
	if n := hubs[3].CtrlDataPlaneStreamCount(node.UUID); n != 0 {
		t.Fatalf("new leader 3 carried %d data-plane streams on ctrl", n)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// TestFormerLeaderWatcherDoesNotCloseRestoredLeaderOnRapidFlap verifies that a
// rapid M1 -> M2 -> M1 leadership flap while watchFormerLeaderRoute(M1) has an
// in-flight failing probe never closes live connections to the restored active
// leader M1 — both when formerLeaderWatcher.cancel(1) aborts the probe and when
// the probe returns failure right before cancel runs.
func TestFormerLeaderWatcherDoesNotCloseRestoredLeaderOnRapidFlap(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancelOnFlap bool
	}{
		{name: "cancel_aborts_inflight_probe", cancelOnFlap: true},
		{name: "restored_target_guard_before_close", cancelOnFlap: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemberForward(nil, nil, nil, nil, nil)
			f.SetMemberIdentity(2, nil)
			f.routes[1] = "127.0.0.1:19002"
			left, right := net.Pipe()
			t.Cleanup(func() { _ = left.Close(); _ = right.Close() })
			dialed := &memberRouteConns{}
			tracked := dialed.track(tls.Client(left, &tls.Config{ServerName: "member-1"}))
			t.Cleanup(func() { _ = tracked.Close() })
			f.dialed[1] = dialed

			probeEntered := make(chan struct{}, 1)
			releaseProbe := make(chan struct{})
			f.proxies[1] = &httputil.ReverseProxy{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					select {
					case probeEntered <- struct{}{}:
					default:
					}
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-releaseProbe:
						return nil, errors.New("simulated member route failure")
					}
				}),
			}

			// Start after M1 -> M2 with one failure already counted so the very
			// next failed probe would cross memberReachFailuresDown.
			f.observed.Store(&memberLeaderObservation{leader: 2, at: time.Now(), seq: 1})
			f.reach.Store(&memberReach{leader: 1, failures: memberReachFailuresDown - 1})

			var w formerLeaderWatcher
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			w.watchFormer(ctx, f, 1, 2)

			select {
			case <-probeEntered:
			case <-time.After(3 * time.Second):
				t.Fatal("in-flight probe to former leader 1 did not start")
			}

			// Rapid flap back M2 -> M1 while the failing probe is in flight.
			f.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now(), seq: 2})
			if tc.cancelOnFlap {
				w.cancel(1)
			}
			close(releaseProbe)

			done := make(chan struct{})
			go func() {
				w.wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("former leader watcher did not exit after leadership returned to member 1")
			}

			if got := f.dialedCount(1); got != 1 {
				t.Fatalf("dialed connections to restored leader 1 = %d, want 1 (must not close live connections)", got)
			}
			// Verify the underlying tracked connection was not closed.
			readErr := make(chan error, 1)
			go func() {
				buf := make([]byte, 1)
				_ = right.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				_, err := right.Read(buf)
				readErr <- err
			}()
			if err := <-readErr; !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("live connection to restored leader 1 read error = %v, want timeout (connection must stay open)", err)
			}
		})
	}
}

// TestProbeLeaderRoutePreservesSteadyStateFollowerKeepAliveConnections verifies
// that steady-state probeLeaderRoute ticks do not scan f.dialed or flush
// HTTP/1.1 keep-alive pools to non-leader followers (such as obs-sync / ask /
// files).
func TestProbeLeaderRoutePreservesSteadyStateFollowerKeepAliveConnections(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	c.lead(1)

	m2 := c.members[2]
	m3 := c.members[3]
	proxy := m2.forward.proxyTo(3)
	if proxy == nil {
		t.Fatal("member 2 has no proxy to follower 3")
	}

	// Open a steady-state HTTP/1.1 keep-alive connection from member 2 to
	// non-leader follower 3 via /_member/reach (which returns 503 with a small
	// drained body, keeping the HTTP/1.1 connection pooled in Transport).
	probeURL := "https://" + m3.route.Addr().String() + memberReachPath
	doReq := func(t *testing.T) (reused bool) {
		t.Helper()
		trace := &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				reused = info.Reused
			},
		}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, probeURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := proxy.Transport.RoundTrip(req)
		if err != nil {
			t.Fatalf("member 2 -> follower 3 request: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return reused
	}

	if reused := doReq(t); reused {
		t.Fatal("first request to follower 3 unexpectedly reused a connection")
	}
	if got := m2.forward.dialedCount(3); got != 1 {
		t.Fatalf("member 2 dialed connections to follower 3 after first request = %d, want 1", got)
	}

	// Let probeLeaderRoute run multiple steady-state ticks (500 ms each).
	time.Sleep(3*memberLeaderObserveInterval + 200*time.Millisecond)

	if got := m2.forward.dialedCount(3); got != 1 {
		t.Fatalf("member 2 dialed connections to follower 3 after steady-state ticks = %d, want 1 (keep-alive pool must not be flushed)", got)
	}
	if reused := doReq(t); !reused {
		t.Fatal("second request to follower 3 did not reuse the steady-state keep-alive connection")
	}
}
