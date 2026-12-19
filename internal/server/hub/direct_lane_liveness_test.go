package hub

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"gpuworks.ai/gpuworks/internal/proto"
)

// directEntry is the leader as an agent reaches it without the member route:
// the data lane goes to the leader's hub unmarked, the control connection to
// ctrl (nil: the hub too, unmarked). Every connection it accepts is recorded
// with WithRelayedConn, which only the member route does in production: a
// check that read the peer's kernel could read it here, and the direct
// lane's check must not, since behind the splice proxy the peer keeps
// acknowledging after the agent's side is cut (ADR 0110 decision 10.8).
func (c *routeCut) directEntry(ctrl http.HandlerFunc) *httptest.Server {
	c.t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ctrl != nil && r.URL.Query().Get("lane") != proto.LaneData {
			ctrl(w, r)
			return
		}
		c.h.ServeWS(w, r)
	}))
	srv.Config.ConnContext = WithRelayedConn
	srv.Start()
	c.t.Cleanup(srv.Close)
	return srv
}

// inProcessRelay is this member's own relay of the agent's control
// connection to its hub (RelayInProcess), as a leader runs it for the agents
// that reach it (app memberAgentRelay).
func (c *routeCut) inProcessRelay() http.HandlerFunc {
	relay := NewAgentRelay(nil, func(_ context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
		return c.h.RelayInProcess(lane, sessionID, remote), 1, true, nil
	}, func() (uint64, bool) { return 1, true })
	c.t.Cleanup(relay.Close)
	return func(w http.ResponseWriter, r *http.Request) { relay.ServeWS(w, r, "198.51.100.7:4242") }
}

// behindSplice puts a splice proxy entry in front of srv for the agent.
func (c *routeCut) behindSplice(srv *httptest.Server) *spliceProxy {
	c.t.Helper()
	p := newSpliceProxy(c.t, srv.Listener.Addr().String())
	c.dial = p.URL()
	return p
}

// On a cluster member, a data lane that reached the leader directly is
// checked like a forwarded one (ADR 0110 decision 10.8), whether the
// session's control connection came directly too (GWKS-820) or another
// member relays it (GWKS-783, the scope decision 10.8 took over from 10.7):
// answered pings keep it; once the path
// between the proxy entry and the agent stops carrying it is closed at most
// a ping interval plus a ping timeout after the cut, not before a whole
// timeout without an answer or a byte, though the proxy's kernel goes on
// acknowledging what the leader sends. The tunnel in flight fails with the
// retryable data-lane error, the agent hears of it over its control
// connection and dials a new lane, and a request afterwards takes that lane
// on the same session.
//
//	go test ./internal/server/hub -count=1 -run '^TestAClusterMemberClosesADirectDataLaneThatStopsAnswering$'
func TestAClusterMemberClosesADirectDataLaneThatStopsAnswering(t *testing.T) {
	t.Run("direct control", func(t *testing.T) { closesADirectDataLane(t, nil, false) })
	t.Run("control relayed by another member", func(t *testing.T) {
		closesADirectDataLane(t, func(c *routeCut) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { c.g.relay.ServeWS(w, r, "198.51.100.7:4242") }
		}, true)
	})
}

// closesADirectDataLane is TestAClusterMemberClosesADirectDataLaneThatStopsAnswering
// with ctrl, when not nil, serving the agent's control connection; relayed
// says it reaches the leader over the member route.
func closesADirectDataLane(t *testing.T, ctrl func(c *routeCut) http.HandlerFunc, relayed bool) {
	c := newRouteCut(t)
	c.h.SetClusterMember()
	var serveCtrl http.HandlerFunc
	if ctrl != nil {
		serveCtrl = ctrl(c)
	}
	link := c.behindSplice(c.directEntry(serveCtrl))
	c.startAgent()
	sess, lane := c.session(nil)
	if sess.path.memberRoute != relayed {
		t.Fatalf("the session reached the leader over the member route: %t, want %t", sess.path.memberRoute, relayed)
	}
	laneTick := func(wait livenessWait, d int64) func(*livenessTick) bool {
		return func(k *livenessTick) bool {
			return k.s == sess && k.checked == lane && k.check == checkDirectLane && k.wait == wait && k.d == time.Duration(d)
		}
	}

	first := c.clock.await(t, laneTick(livenessWaitPing, livenessPingInterval.Load()), "the check of a direct data lane on a cluster member")
	first.fire()
	c.clock.await(t, func(k *livenessTick) bool {
		return laneTick(livenessWaitPing, livenessPingInterval.Load())(k) && k != first
	}, "the round after an answered ping")
	if lane.IsClosed() {
		t.Fatal("a direct data lane whose pings are answered was closed")
	}

	engine := newChainEngine(t)
	inFlight := c.request(engine)

	link.cutDataLanes()
	interval := c.clock.await(t, laneTick(livenessWaitPing, livenessPingInterval.Load()), "the next ping after the cut")
	fired := fireUnansweredLaneSamples(t, c.clock, sess, lane, checkDirectLane, interval, nil)

	if err := tunnelError(t, inFlight); !errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("the tunnel in flight failed with %v, want ErrDataLaneUnavailable", err)
	}
	if !lane.IsClosed() {
		t.Fatal("the dead direct data lane is still open")
	}
	if got := sess.endedFor(); got != "" {
		t.Fatalf("the session whose own connection carries ended as %q", got)
	}
	deadLine := "direct data lane stopped answering; closed it and asked the agent for a new one"
	waitFor(t, sessionEndWait, func() bool { return len(c.log.lines(deadLine)) >= 1 }, "the line for the dead lane")
	if lines := c.log.lines(deadLine); len(lines) != 1 {
		t.Fatalf("want one line for the dead lane, got %q", lines)
	}

	got := openAfterVerdict(t, c, engine)
	if took := time.Since(fired); took >= dataLaneReattachWait {
		t.Fatalf("the agent's next lane came %s after the verdict, beyond the reattach wait", took)
	}
	if s := c.h.session(c.uuid); s != sess {
		t.Fatal("the request after the verdict rode another session")
	}
	close(engine.release)
	got.finish(t, "the request on the agent's next lane")
	sess.dataMu.Lock()
	fresh := sess.data
	sess.dataMu.Unlock()
	if fresh == nil || fresh == lane {
		t.Fatal("the session has no new data lane")
	}
	// The path heals: the old lane's close reaches the agent, which would
	// otherwise wait on it until it stops.
	link.release()
}

// openAfterVerdict opens a tunnel to engine on the node's next lane and reads
// the first part of the answer.
func openAfterVerdict(t *testing.T, c *routeCut, engine *chainEngine) *chainRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), sessionEndWait)
	defer cancel()
	conn, err := c.h.OpenTunnel(ctx, c.uuid, engine.addr)
	if err != nil {
		t.Fatalf("the request after the verdict failed: %v", err)
	}
	if _, err := io.WriteString(conn, "request\n"); err != nil {
		t.Fatal(err)
	}
	r := &chainRequest{conn: conn, in: bufio.NewReader(conn)}
	_ = conn.SetReadDeadline(time.Now().Add(sessionEndWait))
	if line, err := r.in.ReadString('\n'); err != nil || line != "part1\n" {
		t.Fatalf("the request after the verdict read %q, %v", line, err)
	}
	return r
}

// The S23 form of the cut, on the production timers: a splice proxy entry in
// front of a cluster member loses its path to the agent, both of the agent's
// connections with it, while it keeps reading what the leader sends. The
// leader closes the direct data lane within the bound of decision 10.8 (a
// ping interval plus a ping timeout, 4 s, with half a second for the
// scheduler), and a chat request sent through the gateway just after the cut
// gets the retryable 503 DATA_LANE_UNAVAILABLE with Retry-After within the 5 s
// the gateway owes it, instead of hanging until the session's keepalive
// gives up. The session is not ended for it. When the path heals the agent
// reads the notice the leader sent over its control connection, dials a new
// lane, and a request takes it.
//
//	go test ./internal/server/hub -count=1 -run '^TestADirectLaneBehindACutProxyEntryClosesWithinTheBound$'
func TestADirectLaneBehindACutProxyEntryClosesWithinTheBound(t *testing.T) {
	c := newRouteCut(t)
	c.h.livenessTimer = nil // the production timers: the bound is the wall clock's
	c.h.SetClusterMember()
	link := c.behindSplice(c.directEntry(nil))
	port, _ := heldEngine(t)
	gw := newTestGateway(t, c.h, c.uuid, "direct-cut", port)
	c.startAgent()
	sess, lane := c.session(nil)

	link.cut()
	cut := time.Now()
	answered := gw.ask()

	waitFor(t, sessionEndWait, lane.IsClosed, "the direct data lane behind the cut entry to close")
	if took, bound := time.Since(cut), 4500*time.Millisecond; took > bound {
		t.Fatalf("the direct data lane closed %s after the cut, want at most %s", took, bound)
	}
	var a gatewayAnswer
	select {
	case a = <-answered:
	case <-time.After(sessionEndWait):
		t.Fatal("the gateway did not answer the request sent after the cut")
	}
	if took := time.Since(cut); took >= 5*time.Second {
		t.Fatalf("the gateway answered the request sent after the cut %s later, want under 5s", took)
	}
	a.requireDataLaneUnavailable(t)
	if got := sess.endedFor(); got != "" {
		t.Fatalf("the session ended as %q; only its lane is dead", got)
	}

	link.release()
	engine := newChainEngine(t)
	got := openAfterVerdict(t, c, engine)
	if s := c.h.session(c.uuid); s != sess {
		t.Fatal("the request after the path healed rode another session")
	}
	close(engine.release)
	got.finish(t, "the request on the lane dialed after the path healed")
}

// A direct lane on a cluster member counts the bytes it delivers as well as
// the pong: bytes from the agent restart the timeout of the same unanswered
// ping, and a whole timeout after them with nothing closes the lane, the
// session going on.
//
//	go test ./internal/server/hub -count=1 -run '^TestADirectLaneThatStillDeliversIsNotClosed$'
func TestADirectLaneThatStillDeliversIsNotClosed(t *testing.T) {
	activity := &laneActivity{}
	l := newSilentLane(t, activity, laneVia{id: "lane-820", activity: activity, checkedDirect: true}, checkDirectLane)
	sample := l.firstSample(t)
	for i := 1; i < samplesPerTimeout(); i++ {
		sample = l.fireOpen(t, sample, "a direct lane not yet a whole timeout without an answer")
	}
	update := []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := l.agentRaw.Write(update); err != nil {
		t.Fatal(err)
	}
	waitFor(t, sessionEndWait, func() bool { return l.activity.load().read >= uint64(len(update)) }, "the bytes to arrive")
	sample = l.fireOpen(t, sample, "a direct lane that delivered during the timeout")
	l.fireUntilDead(t, sample, samplesPerTimeout())
}

// What the direct lane's check counts as bytes is read above the WebSocket
// (activityConn over websocket.NetConn, as serveDataLane wraps it): a ping
// frame, which an L7 proxy entry may send on its own, is answered inside the
// WebSocket and counts for nothing; a message from the agent counts.
//
//	go test ./internal/server/hub -count=1 -run '^TestWebSocketPingsDoNotCountAsADataLaneDelivering$'
func TestWebSocketPingsDoNotCountAsADataLaneDelivering(t *testing.T) {
	activity := &laneActivity{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn := activityConn{Conn: websocket.NetConn(context.Background(), ws, websocket.MessageBinary), activity: activity}
		_, _ = io.Copy(io.Discard, conn)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), sessionEndWait)
	defer cancel()
	//nolint:bodyclose // coder/websocket.Dial owns handshake bodies.
	client, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):], nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.CloseNow() })
	// The client's reader answers nothing; it only lets Ping see its pong.
	_ = client.CloseRead(context.Background())
	for i := 0; i < 3; i++ {
		if err := client.Ping(ctx); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
	if n := activity.load().read; n != 0 {
		t.Fatalf("three answered WebSocket pings counted as %d bytes delivered", n)
	}
	if err := client.Write(ctx, websocket.MessageBinary, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, sessionEndWait, func() bool { return activity.load().read == 3 }, "the message's three bytes to count")
}

// Which direct lanes the leader checks (decision 10.8): on a cluster member,
// every one, whether its control connection reached it directly, through its
// own in-process relay, or through another member's relay (GWKS-783: the
// user chose on 2026-12-08 to give 10.8 the scope of 10.7); none on a single
// server, where the lane's own yamux keepalive stays the judge.
//
//	go test ./internal/server/hub -count=1 -run '^TestWhichDirectDataLanesTheLeaderChecks$'
func TestWhichDirectDataLanesTheLeaderChecks(t *testing.T) {
	for _, tc := range []struct {
		name          string
		clusterMember bool
		ctrl          func(c *routeCut) http.HandlerFunc
		checked       bool
	}{
		{name: "direct control on a cluster member", clusterMember: true, checked: true},
		{name: "in-process relay on a cluster member", clusterMember: true, ctrl: (*routeCut).inProcessRelay, checked: true},
		{name: "control relayed by another member", clusterMember: true, ctrl: func(c *routeCut) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { c.g.relay.ServeWS(w, r, "198.51.100.7:4242") }
		}, checked: true},
		{name: "single server", clusterMember: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRouteCut(t)
			if tc.clusterMember {
				c.h.SetClusterMember()
			}
			var ctrl http.HandlerFunc
			if tc.ctrl != nil {
				ctrl = tc.ctrl(c)
			}
			c.dial = c.directEntry(ctrl).URL
			c.startAgent()
			sess, lane := c.session(nil)
			if tc.checked {
				c.clock.await(t, func(k *livenessTick) bool {
					return k.s == sess && k.checked == lane && k.check == checkDirectLane
				}, "the check of the direct data lane")
				return
			}
			engine := newChainEngine(t)
			r := c.request(engine)
			close(engine.release)
			r.finish(t, "a request on the direct lane")
			if n := c.clock.timers(lane); n != 0 {
				t.Fatalf("a check asked for %d timers on a direct lane it does not judge", n)
			}
		})
	}
}
