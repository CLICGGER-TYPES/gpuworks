package hub

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// The member-route cut of GWKS-708, with real components end to end: the
// agent's own connection code, two AgentRelays standing for the entry member
// F and another member G in front of one leader hub, each reaching the
// leader's ServeWS over WebSocket with the member route's relay mark, and
// each forwarding the agent's data lane to the leader through a reverse
// proxy, as memberForward.proxyTo does. The entry hands both of the agent's
// connections to one member at a time.
//
// The cut is a black hole on both of F's legs to the leader: writes succeed
// and nothing is delivered, a close included, as with packets dropped by a
// firewall. The liveness timers are the test's: it fires them, so nothing
// waits on the wall clock for a verdict.
type routeCut struct {
	t      *testing.T
	h      *Hub
	log    *retireLog
	clock  *livenessClock
	leader *httptest.Server
	entry  *httptest.Server
	f, g   *memberLeg
	via    atomic.Pointer[memberLeg]
	// dataVia, when set, is the member the entry hands the agent's data lane
	// to, whatever via says for its control connection.
	dataVia atomic.Pointer[memberLeg]
	uuid    string
	token   string
	parked  chan string
	// dial is the address the agent dials, the entry unless a test puts a
	// path in front of it.
	dial string
}

// memberLeg is one member's way to the leader: its relay for the agent's
// control connection and its byte forwarding for the data lane, both over a
// path the test can black-hole.
type memberLeg struct {
	relay *AgentRelay
	data  *httputil.ReverseProxy
	hole  *blackHole
}

// Its tests must not run in parallel with the retirement tests: the timers
// are matched by the package-wide durations, which shortRetirePoll changes.
func newRouteCut(t *testing.T) *routeCut {
	t.Helper()
	// Not shortRetirePoll: the liveness durations asked for are the
	// production ones, and no timer of this hub fires unless the test fires it.
	c := &routeCut{t: t, h: newTestHub(t), log: &retireLog{}, clock: newLivenessClock(), parked: make(chan string, 64)}
	c.h.log = slog.New(slog.NewTextHandler(c.log, nil))
	t.Cleanup(func() {
		if t.Failed() {
			c.log.mu.Lock()
			t.Logf("hub log:\n%s", c.log.b.String())
			c.log.mu.Unlock()
		}
	})
	c.h.livenessTimer = c.clock.after
	c.h.waits.parkedHook = func(site string) {
		select {
		case c.parked <- site:
		default:
		}
	}
	// The open after the end waits for the agent's reconnect through G; the
	// budget's own length is session_wait_budget_test.go's subject.
	c.h.waits.tunnelBudget = sessionEndWait
	c.uuid, c.token = newTestNode(t, c.h.store)
	// The leader's member route: an agent control connection arriving on it
	// is a relay's, marked as the member route marks it.
	c.leader = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every agent connection here came over the member route, the data
		// lane included, as serveForwarded marks them (its own test is in
		// app).
		r = r.WithContext(WithRelayedSessionID(r.Context(), r.Header.Get("X-Test-Relayed-Session")))
		c.h.ServeWS(w, r)
	}))
	c.f, c.g = c.newLeg(), c.newLeg()
	c.via.Store(c.f)
	c.entry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if leg := c.dataVia.Load(); leg != nil && r.URL.Query().Get("lane") == proto.LaneData {
			leg.data.ServeHTTP(w, r)
			return
		}
		leg := c.via.Load()
		if leg == nil {
			// The entry hands the agent to the leader itself: no member
			// route, no mark.
			c.h.ServeWS(w, r)
			return
		}
		if r.URL.Query().Get("lane") == proto.LaneData {
			leg.data.ServeHTTP(w, r)
			return
		}
		leg.relay.ServeWS(w, r, "198.51.100.7:4242")
	}))
	c.dial = c.entry.URL
	t.Cleanup(func() {
		c.f.relay.Close()
		c.g.relay.Close()
		c.entry.Close()
		c.h.StopSessions()
		c.leader.Close()
		c.f.hole.release()
		c.g.hole.release()
	})
	return c
}

func (c *routeCut) newLeg() *memberLeg {
	leg := &memberLeg{hole: &blackHole{}}
	transport := &http.Transport{DialContext: leg.hole.dial}
	c.t.Cleanup(transport.CloseIdleConnections)
	attach := func(ctx context.Context, lane, sessionID, _ string) (net.Conn, uint64, bool, error) {
		target := "ws" + strings.TrimPrefix(c.leader.URL, "http") + "/api/v1/agent/connect"
		if lane != "" {
			target += "?lane=" + lane
		}
		//nolint:bodyclose // coder/websocket.Dial owns handshake bodies; NetConn below owns the upgraded connection.
		ws, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: &http.Transport{DialContext: leg.hole.dial}},
			HTTPHeader: http.Header{"X-Test-Relayed-Session": []string{sessionID}},
		})
		if err != nil {
			return nil, 0, false, err
		}
		return wsconn.WrapCloseNow(websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws.CloseNow), 1, true, nil
	}
	leg.relay = NewAgentRelay(nil, attach, func() (uint64, bool) { return 1, true })
	target, err := url.Parse(c.leader.URL)
	if err != nil {
		c.t.Fatal(err)
	}
	leg.data = httputil.NewSingleHostReverseProxy(target)
	leg.data.Transport = transport
	return leg
}

// startAgent runs the agent against the entry and connects it again each
// time its connection ends, as the agent process does.
func (c *routeCut) startAgent() {
	c.t.Helper()
	set := agentconn.NewRetiringLanes(slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for attempt := 0; ctx.Err() == nil && attempt < 50; attempt++ {
			agent := agentconn.New(agentconn.Credentials{ServerURL: c.dial, NodeUUID: c.uuid, NodeToken: c.token, DataLane: true}, nil, noopHandlers{}, emptyProber{}, slog.Default())
			agent.SetRetiringLanes(set)
			_ = agent.Run(ctx)
		}
	}()
	c.t.Cleanup(func() { cancel(); <-done; set.Close() })
}

// session waits for the node's session other than not, with a data lane
// attached, and returns it and the lane.
func (c *routeCut) session(not *Session) (*Session, *yamux.Session) {
	c.t.Helper()
	var s *Session
	var lane *yamux.Session
	waitFor(c.t, sessionEndWait, func() bool {
		s = c.h.session(c.uuid)
		if s == nil || s == not {
			return false
		}
		s.dataMu.Lock()
		defer s.dataMu.Unlock()
		lane = s.data
		return lane != nil && !lane.IsClosed()
	}, "a session with its data lane on the leader")
	return s, lane
}

// request opens a tunnel to engine through the leader and reads the first
// part of its answer.
func (c *routeCut) request(engine *chainEngine) *chainRequest {
	c.t.Helper()
	return (&retireChain{t: c.t, hubs: map[uint64]*Hub{1: c.h}, uuid: c.uuid}).request(1, engine)
}

// forgetParked drops what waiters reported so far.
func (c *routeCut) forgetParked() {
	for {
		select {
		case <-c.parked:
		default:
			return
		}
	}
}

// awaitParked waits for an open to block at site.
func (c *routeCut) awaitParked(site string) {
	c.t.Helper()
	timeout := time.After(sessionEndWait)
	for {
		select {
		case got := <-c.parked:
			if got == site {
				return
			}
		case <-timeout:
			c.t.Fatalf("no open blocked at %s", site)
		}
	}
}

// moveToG is the entry member's verdict on its cut route (it ends the
// sessions it relays) and the entry layer taking it out: the agent's next
// connection reaches the leader through G.
func (c *routeCut) moveToG() {
	c.via.Store(c.g)
	c.f.relay.DropAll()
}

// tunnelError reads the next part of an answer in flight and returns how the
// read failed.
func tunnelError(t *testing.T, r *chainRequest) error {
	t.Helper()
	_ = r.conn.SetReadDeadline(time.Now().Add(sessionEndWait))
	line, err := r.in.ReadString('\n')
	if err == nil {
		t.Fatalf("the tunnel on the cut path answered %q", line)
	}
	return err
}

// A relayed session whose member route stops carrying is ended by the leader
// itself, as relay_lost, once a ping goes unanswered: the entry member has
// not ended the relay yet. The tunnel in flight fails at once with the
// retryable data-lane error instead of waiting for its timeout, a tunnel
// opened afterwards waits for the node's next session, and it gets one once
// the agent comes back through another member. A ping that is answered ends
// nothing.
//
//	go test ./internal/server/hub -count=1 -run '^TestLeaderEndsARelayedSessionWhoseMemberRouteStopsCarrying$'
func TestLeaderEndsARelayedSessionWhoseMemberRouteStopsCarrying(t *testing.T) {
	c := newRouteCut(t)
	start := time.Now()
	phase := func(what string) { t.Logf("%s: %s", time.Since(start).Round(time.Millisecond), what) }
	t.Cleanup(func() { phase("cleanup done") })
	c.startAgent()
	old, oldLane := c.session(nil)
	phase("session with its lane")
	ctrlTick := func(wait livenessWait, d int64) func(*livenessTick) bool {
		return func(k *livenessTick) bool {
			return k.s == old && k.checked == old.ysess && k.check == checkRelayedSession && k.wait == wait && k.d == time.Duration(d)
		}
	}

	// Healthy: the relay answers, and the check only waits for the next round.
	// Without the leader's own check no timer is ever asked for: the await
	// fails naming the missing check rather than a later symptom.
	first := c.clock.await(t, ctrlTick(livenessWaitPing, livenessPingInterval.Load()), "the leader's liveness check of the relayed session (watchRelay never started)")
	first.fire()
	c.clock.await(t, func(k *livenessTick) bool {
		return ctrlTick(livenessWaitPing, livenessPingInterval.Load())(k) && k != first
	}, "the round after an answered ping")
	if old.isClosed() {
		t.Fatalf("a relayed session whose pings are answered ended: %s", old.endedFor())
	}

	engine := newChainEngine(t)
	inFlight := c.request(engine)

	phase("healthy round checked, tunnel in flight")
	c.f.hole.setCut(true)
	interval := c.clock.await(t, ctrlTick(livenessWaitPing, livenessPingInterval.Load()), "the next ping after the cut")
	interval.fire()
	timeout := c.clock.await(t, ctrlTick(livenessWaitAnswer, livenessPingTimeout.Load()), "the unanswered ping's deadline")
	if bound := interval.d + timeout.d; bound > 4*time.Second {
		t.Fatalf("a relayed session is judged after %s without an answer, want at most 4s", bound)
	}
	fired := time.Now()
	timeout.fire()
	select {
	case <-old.closed:
	case <-time.After(sessionEndWait):
		t.Fatal("the leader did not end the relayed session once its ping went unanswered")
	}
	phase("session ended")
	if got := old.endedFor(); got != endRelayLost {
		t.Fatalf("the relayed session ended as %q, want %q", got, endRelayLost)
	}
	if n := c.f.relay.Count(); n != 1 {
		t.Fatalf("the entry member relays %d agent connections, want 1: the leader judged without it", n)
	}

	// The lane closed rather than retiring, so the tunnel in flight fails now
	// with the error the gateway answers as a retryable 503. Under the
	// yamux keepalive or a WebSocket close handshake (5 s) it would take
	// longer than the bound below.
	if err := tunnelError(t, inFlight); !errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("the tunnel in flight failed with %v, want ErrDataLaneUnavailable", err)
	}
	if took := time.Since(fired); took >= 4*time.Second {
		t.Fatalf("the tunnel in flight failed %s after the verdict", took)
	}
	if !oldLane.IsClosed() {
		t.Fatal("the relayed session's data lane is still open")
	}
	if lines := c.log.lines("data lane retiring"); len(lines) != 0 {
		t.Fatalf("a lane on the cut path was retired: %q", lines)
	}

	// A request after the end waits for the node's next session.
	type opened struct {
		conn net.Conn
		err  error
	}
	next := make(chan opened, 1)
	c.forgetParked()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sessionEndWait)
		defer cancel()
		conn, err := c.h.OpenTunnel(ctx, c.uuid, engine.addr)
		next <- opened{conn, err}
	}()
	c.awaitParked(waitSiteSession)
	phase("open parked for the next session")
	c.moveToG()
	phase("relay dropped")
	got := <-next
	phase("open answered")
	if got.err != nil {
		t.Fatalf("the request after the end failed: %v", got.err)
	}
	fresh, _ := c.session(old)
	if fresh.sessionID == old.sessionID {
		t.Fatal("the agent came back with the same relayed session")
	}
	if _, err := io.WriteString(got.conn, "request\n"); err != nil {
		t.Fatal(err)
	}
	request := &chainRequest{conn: got.conn, in: bufio.NewReader(got.conn)}
	_ = got.conn.SetReadDeadline(time.Now().Add(sessionEndWait))
	if line, err := request.in.ReadString('\n'); err != nil || line != "part1\n" {
		t.Fatalf("the request after the end read %q, %v", line, err)
	}
	close(engine.release)
	request.finish(t, "the request after the agent came back through another member")
	phase("request finished")
}

// The other order: the entry member ends the relay and the agent comes back
// through another member before the leader's own verdict, so the old session
// ends as session_replaced and its lane retires on the cut path, where the
// notice is queued and never delivered. The retiring lane stops answering
// pings and is closed, and its tunnel fails with the retryable error instead
// of running until its timeout.
//
//	go test ./internal/server/hub -count=1 -run '^TestRetiringLaneOnACutMemberRouteClosesWhenItStopsAnswering$'
func TestRetiringLaneOnACutMemberRouteClosesWhenItStopsAnswering(t *testing.T) {
	c := newRouteCut(t)
	c.startAgent()
	old, oldLane := c.session(nil)
	engine := newChainEngine(t)
	inFlight := c.request(engine)

	c.f.hole.setCut(true)
	c.moveToG()
	c.session(old)
	if got := old.endedFor(); got != retireSessionReplaced {
		t.Fatalf("the old session ended as %q, want %q", got, retireSessionReplaced)
	}
	laneTick := func(wait livenessWait, d int64) func(*livenessTick) bool {
		return func(k *livenessTick) bool {
			return k.s == old && k.checked == oldLane && k.check == checkRetiringLane && k.wait == wait && k.d == time.Duration(d)
		}
	}
	c.clock.await(t, laneTick(livenessWaitPing, livenessPingInterval.Load()), "the retiring lane's first ping").fire()
	if oldLane.IsClosed() {
		t.Fatal("the retiring lane closed before its ping went unanswered")
	}
	c.clock.await(t, laneTick(livenessWaitAnswer, livenessPingTimeout.Load()), "the retiring lane's unanswered ping").fire()

	if err := tunnelError(t, inFlight); !errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("the tunnel on the retiring lane failed with %v, want ErrDataLaneUnavailable", err)
	}
	waitFor(t, sessionEndWait, func() bool { return len(c.log.lines("data lane retired")) == 1 }, "the retirement to end")
	retiring, lost := c.log.lines("data lane retiring"), c.log.lines("retiring data lane stopped answering")
	if len(retiring) != 1 || !strings.Contains(retiring[0], "reason="+retireSessionReplaced) || len(lost) != 1 {
		t.Fatalf("want one retirement for session_replaced and one closed for silence: %q, %q", retiring, lost)
	}

	// The node's new session serves.
	close(engine.release)
	c.request(engine).finish(t, "a request on the session through the other member")
}

// livenessClock hands the liveness checks timers the test fires. It counts
// the timers asked for per checked yamux session, and fires at once the ones
// lapse accepts: time that runs past them, as on a slow path.
type livenessClock struct {
	mu      sync.Mutex
	pending []*livenessTick
	added   chan struct{}
	asked   map[*yamux.Session]int
	lapse   func(*livenessTick) bool
}

// livenessTick is one timer a check asked for: the session, the yamux
// session it checks, the wait phase, and the duration.
type livenessTick struct {
	clock   *livenessClock
	s       *Session
	checked *yamux.Session
	check   livenessCheck
	wait    livenessWait
	d       time.Duration
	c       chan time.Time
}

func newLivenessClock() *livenessClock {
	return &livenessClock{added: make(chan struct{}), asked: map[*yamux.Session]int{}}
}

func (k *livenessClock) after(s *Session, checked *yamux.Session, check livenessCheck, wait livenessWait, d time.Duration) (<-chan time.Time, func() bool) {
	tick := &livenessTick{clock: k, s: s, checked: checked, check: check, wait: wait, d: d, c: make(chan time.Time, 1)}
	k.mu.Lock()
	k.asked[checked]++
	if k.lapse != nil && k.lapse(tick) {
		k.mu.Unlock()
		tick.c <- time.Now()
		return tick.c, func() bool { return false }
	}
	k.pending = append(k.pending, tick)
	close(k.added)
	k.added = make(chan struct{})
	k.mu.Unlock()
	return tick.c, func() bool { return k.take(tick) }
}

// take removes tick from the pending timers, reporting whether it was there.
func (k *livenessClock) take(tick *livenessTick) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i, p := range k.pending {
		if p == tick {
			k.pending = append(k.pending[:i], k.pending[i+1:]...)
			return true
		}
	}
	return false
}

// await returns a pending timer match accepts, waiting for one to be asked
// for.
func (k *livenessClock) await(t *testing.T, match func(*livenessTick) bool, what string) *livenessTick {
	t.Helper()
	timeout := time.After(sessionEndWait)
	for {
		k.mu.Lock()
		added := k.added
		for _, p := range k.pending {
			if match(p) {
				k.mu.Unlock()
				return p
			}
		}
		k.mu.Unlock()
		select {
		case <-added:
		case <-timeout:
			t.Fatalf("no timer for %s", what)
		}
	}
}

// awaitOrClosed waits for either done to close or a pending timer match
// accepts to be asked for, within bound. It reports whether done closed.
func (k *livenessClock) awaitOrClosed(t *testing.T, done <-chan struct{}, match func(*livenessTick) bool, bound time.Duration, what string) (*livenessTick, bool) {
	t.Helper()
	timeout := time.After(bound)
	for {
		select {
		case <-done:
			return nil, true
		default:
		}
		k.mu.Lock()
		added := k.added
		for _, p := range k.pending {
			if match(p) {
				k.mu.Unlock()
				return p, false
			}
		}
		k.mu.Unlock()
		select {
		case <-done:
			return nil, true
		case <-added:
		case <-timeout:
			t.Fatalf("neither closed nor got timer for %s within %s", what, bound)
		}
	}
}

// timers reports how many timers a check of checked asked for.
func (k *livenessClock) timers(checked *yamux.Session) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.asked[checked]
}

// fire fires the timer once, if it is still pending.
func (tick *livenessTick) fire() {
	if tick.clock.take(tick) {
		tick.c <- time.Now()
	}
}

// blackHole is a network path the test cuts: once cut, its connections take
// every write and deliver nothing, neither bytes nor a close, in either
// direction, as when a firewall drops the packets.
type blackHole struct {
	ioMu   sync.RWMutex
	cut    atomic.Bool
	mu     sync.Mutex
	parked []net.Conn // connections closed on the cut side, kept open beyond it
}

// setCut toggles the black hole while serialized against in-flight Writes so
// no write that started before the cut can push bytes onto the underlying
// socket after setCut(true) returns.
func (b *blackHole) setCut(cut bool) {
	b.ioMu.Lock()
	b.cut.Store(cut)
	b.ioMu.Unlock()
}

func (b *blackHole) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &holeConn{Conn: conn, hole: b, closed: make(chan struct{})}, nil
}

// release closes what the cut kept open.
func (b *blackHole) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, conn := range b.parked {
		_ = conn.Close()
	}
	b.parked = nil
}

type holeConn struct {
	net.Conn
	hole   *blackHole
	once   sync.Once
	closed chan struct{}
}

func (c *holeConn) Write(p []byte) (int, error) {
	c.hole.ioMu.RLock()
	defer c.hole.ioMu.RUnlock()
	if c.hole.cut.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *holeConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if !c.hole.cut.Load() {
			return n, err
		}
		if err != nil {
			// The far end closed: on a cut path that never arrives.
			<-c.closed
			return 0, net.ErrClosed
		}
	}
}

// Close on a cut path ends this side only: the far end never learns of it.
func (c *holeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	if c.hole.cut.Load() {
		// A read blocked on the socket returns (and then waits on closed),
		// while the socket itself stays open: no FIN reaches the far end.
		_ = c.Conn.SetReadDeadline(time.Unix(1, 0))
		c.hole.mu.Lock()
		c.hole.parked = append(c.hole.parked, c.Conn)
		c.hole.mu.Unlock()
		return nil
	}
	return c.Conn.Close()
}
