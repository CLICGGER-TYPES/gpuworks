//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	yamux "github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// cutProxy relays TCP to a member's route until it is cut. Cut, it drops
// what it reads in both directions and leaves every connection open, as a
// firewall that drops a port's packets does: nothing is refused, nothing
// arrives. Connections accepted while cut stay silent too; once restored, new
// connections relay again and the silenced ones stay silent.
type cutProxy struct {
	ln     net.Listener
	target string
	cut    atomic.Bool
	// refuseNew closes every connection accepted from now on at once and
	// leaves the open ones relaying, as a peer that stopped accepting does.
	refuseNew atomic.Bool
	mu        sync.Mutex
	conns     []*cutConn
}

type cutConn struct {
	dead       atomic.Bool
	client, up net.Conn
}

func newCutProxy(t *testing.T, target string) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{ln: ln, target: target}
	go p.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.client.Close()
			if c.up != nil {
				_ = c.up.Close()
			}
		}
	})
	return p
}

func (p *cutProxy) addr() string { return p.ln.Addr().String() }

func (p *cutProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		if p.refuseNew.Load() {
			_ = client.Close()
			continue
		}
		c := &cutConn{client: client}
		c.dead.Store(p.cut.Load())
		p.mu.Lock()
		p.conns = append(p.conns, c)
		p.mu.Unlock()
		if c.dead.Load() {
			continue
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		c.up = up
		p.mu.Unlock()
		go c.pipe(up, client)
		go c.pipe(client, up)
	}
}

func (c *cutConn) pipe(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !c.dead.Load() {
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			if !c.dead.Load() {
				_ = dst.Close()
			}
			return
		}
	}
}

// reset tears down every connection the proxy relays, as a middlebox that
// resets the route does: both ends see the connection end at once. A stall
// through a userspace proxy (setCut) is not judged dead by the leader's leg:
// the proxy's kernel keeps acknowledging and its reads keep draining, and a
// stopped reader is backpressure (ADR 0110 decision 10, item 6). A stall the
// leader would judge needs a real packet drop, which the hub's netns tests make.
func (p *cutProxy) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.client.Close()
		if c.up != nil {
			_ = c.up.Close()
		}
	}
}

func (p *cutProxy) setCut(cut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut.Store(cut)
	if cut {
		for _, c := range p.conns {
			c.dead.Store(true)
		}
	}
}

// readyz is a member's answer to the readiness probe, and the refusal code.
func readyz(t *testing.T, m *forwardMember) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(m.public.URL + "/api/v1/readyz")
	if err != nil {
		t.Fatalf("readyz on member %d did not answer: %v", m.id, err)
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get(businessRefusalHeader)
}

func waitReadyz(t *testing.T, m *forwardMember, status int, reason string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		got, refusal := readyz(t, m)
		if got == status && refusal == reason {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("member %d readyz = %d %q after %s; want %d %q", m.id, got, refusal, within, status, reason)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A follower whose route to the leader is cut (its packets dropped, as by a
// firewall) stops saying it is ready, with the code leader_unreachable, and
// refuses business at once instead of letting it hang. The leader and the
// other follower stay ready. Once the route carries again, so does the
// follower.
func TestFollowerReadinessFollowsItsRouteToTheLeader(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	proxy := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[3].forward.SetMemberRoute(1, proxy.addr())
	c.lead(1)
	follower := c.members[3]
	waitReadyz(t, follower, http.StatusOK, "", 5*time.Second)
	if status, body, _ := forwardGet(t, follower.public.URL+"/api/v1/nodes"); status != http.StatusOK || !strings.HasPrefix(body, "member=1 ") {
		t.Fatalf("business through the follower before the cut = %d %q", status, body)
	}

	proxy.setCut(true)
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, 20*time.Second)
	for _, id := range []uint64{1, 2} {
		if status, refusal := readyz(t, c.members[id]); status != http.StatusOK {
			t.Fatalf("member %d readyz = %d %q while only member 3's route is cut", id, status, refusal)
		}
	}
	client := &http.Client{Timeout: 2 * time.Second}
	started := time.Now()
	resp, err := client.Get(follower.public.URL + "/api/v1/nodes")
	if err != nil {
		t.Fatalf("business through the cut follower hung: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(businessRefusalHeader) != refusalLeaderUnreachable {
		t.Fatalf("business through the cut follower = %d %q", resp.StatusCode, resp.Header.Get(businessRefusalHeader))
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("the refusal took %s; want it at once", took)
	}

	proxy.setCut(false)
	waitReadyz(t, follower, http.StatusOK, "", 20*time.Second)
	if status, body, _ := forwardGet(t, follower.public.URL+"/api/v1/nodes"); status != http.StatusOK || !strings.HasPrefix(body, "member=1 ") {
		t.Fatalf("business through the follower after the route came back = %d %q", status, body)
	}
}

// During an election every member is without a known leader. Readiness does
// not drop for that: an entry layer would otherwise take the whole pool out
// for every election. Business is refused at once with no_known_leader, as
// before.
func TestNoKnownLeaderLeavesReadinessAlone(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	for _, m := range c.members {
		if status, refusal := readyz(t, m); status != http.StatusOK {
			t.Fatalf("member %d readyz without a known leader = %d %q", m.id, status, refusal)
		}
		if status, _, header := forwardGet(t, m.public.URL+"/api/v1/nodes"); status != http.StatusServiceUnavailable || header.Get(businessRefusalHeader) != refusalNoKnownLeader {
			t.Fatalf("member %d business without a known leader = %d %q", m.id, status, header.Get(businessRefusalHeader))
		}
	}
}

// On the member route the probe path needs a member certificate and an
// admitted member, and says whether the member reached leads.
func TestMemberReachAnswersOnlyAdmittedMembers(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	c.lead(1)
	reach := func(from *forwardMember, to *forwardMember) (int, string) {
		t.Helper()
		config := &tls.Config{Certificates: []tls.Certificate{from.cert}, RootCAs: c.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 5 * time.Second}
		resp, err := client.Get("https://" + to.route.Addr().String() + memberReachPath)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get(businessRefusalHeader)
	}
	if status, _ := reach(c.members[2], c.members[1]); status != http.StatusNoContent {
		t.Fatalf("the leader answered the probe %d; want 204", status)
	}
	if status, refusal := reach(c.members[2], c.members[3]); status != http.StatusServiceUnavailable || refusal != refusalNotTheLeader {
		t.Fatalf("a member that does not lead answered the probe %d %q", status, refusal)
	}
	before := c.refused(refusalNotTheLeader)
	reach(c.members[2], c.members[3])
	if got := c.refused(refusalNotTheLeader); got != before {
		t.Fatalf("a probe was counted as refused business: %d -> %d", before, got)
	}
	c.members[1].admit.Store(false)
	if status, _ := reach(c.members[2], c.members[1]); status != http.StatusForbidden {
		t.Fatalf("the leader answered a member it does not admit %d; want 403", status)
	}
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: c.pool, ServerName: "127.0.0.1"}}, Timeout: 5 * time.Second}
	if resp, err := plain.Get("https://" + c.members[1].route.Addr().String() + memberReachPath); err == nil {
		resp.Body.Close()
		t.Fatalf("a caller without a member certificate was answered %d", resp.StatusCode)
	}
}

// fakeLeaderSessions is the control-plane end a follower's agent relay
// attaches to: the server side of the agent handshake, nothing more.
type fakeLeaderSessions struct{ attached atomic.Int64 }

func (l *fakeLeaderSessions) serve(conn net.Conn, sessionID string, leader uint64) {
	sess, err := yamux.Server(conn, yamux.DefaultConfig(), nil)
	if err != nil {
		return
	}
	defer sess.Close()
	ctrl, err := sess.AcceptStream()
	if err != nil {
		return
	}
	in := bufio.NewReader(ctrl)
	if _, err := in.ReadString('\n'); err != nil { // stream header
		return
	}
	if _, err := in.ReadString('\n'); err != nil { // hello
		return
	}
	l.attached.Add(1)
	fmt.Fprintf(ctrl, `{"t":"registered","d":{"node_uuid":"n","session_id":%q,"member":%d}}`+"\n", sessionID, leader)
	fmt.Fprintf(ctrl, `{"t":"hello","d":{"member":%d}}`+"\n", leader)
	_, _ = io.Copy(io.Discard, in)
}

// relayAgentsThrough gives member m an agent relay whose sessions attach to
// a fake leader end.
func relayAgentsThrough(m *forwardMember, leader *fakeLeaderSessions) {
	f := m.forward
	relay := &memberAgentRelay{forward: f, remote: func(r *http.Request) string { return r.RemoteAddr }}
	relay.relay = hub.NewAgentRelay(nil, func(_ context.Context, _, sessionID, _ string) (net.Conn, uint64, bool, error) {
		id, known := f.observedLeader()
		if !known {
			return nil, 0, false, nil
		}
		near, far := net.Pipe()
		go leader.serve(far, sessionID, id)
		return near, id, true, nil
	}, f.observedLeader)
	f.agents = relay
}

type relayedAgentConn struct {
	sess *yamux.Session
	ctrl *yamux.Stream
	in   *bufio.Reader
}

// dialAgent opens an agent's control connection through m's public listener
// and reads the handshake. status is the HTTP status of a refused upgrade.
func dialAgent(t *testing.T, m *forwardMember) (*relayedAgentConn, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	//nolint:bodyclose // coder/websocket.Dial owns handshake bodies; NetConn below owns the upgraded connection.
	ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(m.public.URL, "http")+agentConnectPath+"?lane=ctrl", nil)
	if err != nil {
		if resp != nil {
			return nil, resp.StatusCode
		}
		t.Fatalf("agent dial: %v", err)
	}
	sess, err := yamux.Client(wsconn.Wrap(websocket.NetConn(context.Background(), ws, websocket.MessageBinary)), yamux.DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	ctrl, err := sess.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(ctrl, `{"kind":"ctrl"}`+"\n"+`{"t":"hello","d":{"node_token":"tok","proto_min":1,"proto_max":9}}`+"\n")
	a := &relayedAgentConn{sess: sess, ctrl: ctrl, in: bufio.NewReader(ctrl)}
	for _, want := range []string{`"t":"registered"`, `"t":"hello"`} {
		_ = ctrl.SetReadDeadline(time.Now().Add(10 * time.Second))
		line, err := a.in.ReadString('\n')
		if err != nil || !strings.Contains(line, want) {
			t.Fatalf("agent handshake: %q, %v; want %s", line, err, want)
		}
	}
	return a, http.StatusSwitchingProtocols
}

// connected reports whether the agent's connection is still open after
// waiting for.
func (a *relayedAgentConn) connected(waitFor time.Duration) bool {
	_ = a.ctrl.SetReadDeadline(time.Now().Add(waitFor))
	_, err := a.in.ReadString('\n')
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// The agents a follower relays cannot reach the leader either once its route
// is down, and an entry layer does not end their sessions when it marks the
// member down. The follower ends them itself, once, on the verdict that takes
// it out of readiness (ADR 0110 decision 10: a route whose packets are
// dropped is judged down later than the election window), so they dial the
// entry again and reach a member that can serve them; it refuses new ones
// while the route stays down. While the route carries, the probes leave
// relayed sessions alone.
func TestFollowerWithoutARouteToTheLeaderEndsTheAgentSessionsItRelays(t *testing.T) {
	c := newForwardCluster(t, 1, 2)
	proxy := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[2].forward.SetMemberRoute(1, proxy.addr())
	follower := c.members[2]
	leader := &fakeLeaderSessions{}
	relayAgentsThrough(follower, leader)
	c.lead(1)
	agent, _ := dialAgent(t, follower)
	if !agent.connected(3 * memberReachInterval) {
		t.Fatal("a relayed agent session was ended while the route to the leader carried")
	}
	if n := follower.forward.agents.relay.Count(); n != 1 {
		t.Fatalf("the follower relays %d agent sessions, want 1", n)
	}

	proxy.setCut(true)
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, 20*time.Second)
	// The same verdict ends the sessions: waiting out the election window
	// past it (memberReachDropAfter) would leave them open well beyond this.
	if agent.connected(2 * time.Second) {
		t.Fatal("the relayed agent session stayed open after the route to the leader was judged down")
	}
	for deadline := time.Now().Add(10 * time.Second); follower.forward.agents.relay.Count() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the follower still relays %d agent sessions with its route down", follower.forward.agents.relay.Count())
		}
	}
	if _, status := dialAgent(t, follower); status != http.StatusServiceUnavailable {
		t.Fatalf("a new agent connection with the route down was answered %d, want 503", status)
	}
	attached := leader.attached.Load()

	proxy.setCut(false)
	waitReadyz(t, follower, http.StatusOK, "", 20*time.Second)
	again, _ := dialAgent(t, follower)
	if !again.connected(3 * memberReachInterval) {
		t.Fatal("an agent relayed after the route came back was ended")
	}
	if got := leader.attached.Load(); got != attached+1 {
		t.Fatalf("the leader end saw %d attachments after recovery, want %d", got, attached+1)
	}
}

// fakeLeaderRoute is a leader's member route that answers every request
// with what answer says now, behind the member's certificate check. kill
// stops it as a killed process does: the listener and every connection
// close, and new dials are refused.
type fakeLeaderRoute struct {
	addr   string
	answer atomic.Pointer[routeAnswer]
	probes chan struct{}
	server *http.Server
	ln     net.Listener
}

type routeAnswer struct {
	status  int
	refusal string
}

func newFakeLeaderRoute(t *testing.T, c *forwardCluster, id uint64, status int, refusal string) *fakeLeaderRoute {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeLeaderRoute{addr: ln.Addr().String(), probes: make(chan struct{}, 64), ln: ln}
	r.set(status, refusal)
	cert := c.certificate(fmt.Sprintf("member-%d", id), int64(id)+10)
	r.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == memberReachPath {
			select {
			case r.probes <- struct{}{}:
			default:
			}
		}
		answer := r.answer.Load()
		if answer.refusal != "" {
			w.Header().Set(businessRefusalHeader, answer.refusal)
		}
		w.WriteHeader(answer.status)
	})}
	config := &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: c.pool, MinVersion: tls.VersionTLS13}
	go func() { _ = r.server.Serve(tls.NewListener(ln, config)) }()
	t.Cleanup(r.kill)
	return r
}

func (r *fakeLeaderRoute) set(status int, refusal string) {
	r.answer.Store(&routeAnswer{status: status, refusal: refusal})
}

func (r *fakeLeaderRoute) kill() { _ = r.server.Close() }

// waitProbes waits for n more probes to reach the route.
func (r *fakeLeaderRoute) waitProbes(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-r.probes:
		case <-time.After(20 * time.Second):
			t.Fatal("the follower stopped probing the leader's route")
		}
	}
}

// probedVerdict is the follower's verdict on the route to leader: "up",
// "down" or "unknown" (no verdict yet).
func probedVerdict(m *forwardMember, leader uint64) string {
	reach := m.forward.reach.Load()
	switch {
	case reach == nil || reach.leader != leader:
		return "unknown"
	case reach.down:
		return "down"
	default:
		return "up"
	}
}

// The probe classifies the leader's answers as ADR 0109 decision 1 (Route)
// says: no answer at all or 403 (this member not admitted on the route) is
// a failure; a 503 with a refusal code (the member reached does not lead or
// does not know who leads) counts neither way and the last verdict stands;
// any other answer came back over the route, so the route carries. A leader
// whose executable predates the probe answers it 400; one that does not
// know a path 404; both carry.
func TestRouteProbeClassifiesTheLeadersAnswers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		refusal string
		want    string
	}{
		{"leader yes", http.StatusNoContent, "", "up"},
		{"leader that predates the probe", http.StatusBadRequest, "", "up"},
		{"path not found", http.StatusNotFound, "", "up"},
		{"server error without a refusal code", http.StatusInternalServerError, "", "up"},
		{"not admitted", http.StatusForbidden, refusalPeerNotAdmitted, "down"},
		{"not the leader", http.StatusServiceUnavailable, refusalNotTheLeader, "unknown"},
		{"leader that lost its own observation", http.StatusServiceUnavailable, refusalNoKnownLeader, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newForwardCluster(t, 2)
			follower := c.members[2]
			route := newFakeLeaderRoute(t, c, 9, tc.status, tc.refusal)
			follower.forward.SetMemberRoute(9, route.addr)
			c.lead(9)
			route.waitProbes(t, memberReachFailuresDown+1)
			time.Sleep(200 * time.Millisecond)
			if got := probedVerdict(follower, 9); got != tc.want {
				t.Fatalf("verdict after %d probes answered %d %q = %s, want %s", memberReachFailuresDown+1, tc.status, tc.refusal, got, tc.want)
			}
			wantReady := http.StatusOK
			if tc.want == "down" {
				wantReady = http.StatusServiceUnavailable
			}
			if status, refusal := readyz(t, follower); status != wantReady {
				t.Fatalf("readyz = %d %q, want %d", status, refusal, wantReady)
			}
		})
	}
}

// A refusal-coded answer leaves the last verdict as it was, either way. When
// the leader's own observation goes stale while the followers still see it
// lead, both followers must not go down together; and a route already down
// does not come up because the leader says it does not lead.
func TestRefusalCodedAnswerKeepsTheLastVerdict(t *testing.T) {
	c := newForwardCluster(t, 2)
	follower := c.members[2]
	route := newFakeLeaderRoute(t, c, 9, http.StatusNoContent, "")
	follower.forward.SetMemberRoute(9, route.addr)
	c.lead(9)
	route.waitProbes(t, 1)
	route.set(http.StatusServiceUnavailable, refusalNoKnownLeader)
	route.waitProbes(t, memberReachFailuresDown+1)
	time.Sleep(200 * time.Millisecond)
	if got := probedVerdict(follower, 9); got != "up" {
		t.Fatalf("a route that carried, then answered %q, is %s; want up", refusalNoKnownLeader, got)
	}
	route.set(http.StatusForbidden, refusalPeerNotAdmitted)
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, 20*time.Second)
	route.set(http.StatusServiceUnavailable, refusalNotTheLeader)
	route.waitProbes(t, memberReachFailuresDown+1)
	time.Sleep(200 * time.Millisecond)
	if got := probedVerdict(follower, 9); got != "down" {
		t.Fatalf("a route that was down, then answered %q, is %s; want down", refusalNotTheLeader, got)
	}
	route.set(http.StatusNoContent, "")
	waitReadyz(t, follower, http.StatusOK, "", 20*time.Second)
}

// When the leader is killed, its route refuses at once, while the followers
// still see it lead until the election ends (in the field the new leader was
// observed about 2.4 s after a kill). A run of refusals is judged down no
// earlier than the floor (memberReachDropAfter, ADR 0106 decision 6), and
// the relayed agent sessions are ended no earlier either: once the new
// leader is observed the relay attaches them to it by itself. The test
// observes the new leader shortly before the floor, with a few probe ticks
// to spare so that a slow readiness poll on a loaded machine does not carry
// it past the floor.
func TestALeaderKillDoesNotEndRelayedSessionsBeforeTheElection(t *testing.T) {
	c := newForwardCluster(t, 2, 3)
	follower := c.members[2]
	old := newFakeLeaderRoute(t, c, 9, http.StatusNoContent, "")
	follower.forward.SetMemberRoute(9, old.addr)
	leader := &fakeLeaderSessions{}
	relayAgentsThrough(follower, leader)
	c.lead(9)
	agent, _ := dialAgent(t, follower)
	old.waitProbes(t, 1)
	old.kill()
	run := waitFailingRun(t, follower, 9)
	spare := 3 * memberLeaderObserveInterval
	readyzStaysOK(t, follower, memberReachDropAfter()-time.Since(run.failingSince)-spare, "during the election after a leader kill")
	if n := follower.forward.agents.relay.Count(); n != 1 {
		t.Fatalf("the follower relays %d agent sessions during the election, want 1", n)
	}
	c.members[3].leader.Store(3)
	follower.leader.Store(3)
	// Wait until the follower has actually observed the new leader, not just
	// until the mock DB holds it: on a loaded runner observeLeader's ticker
	// may lag past the floor if we only checked the store time.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if observed, known := follower.forward.observedLeader(); known && observed == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("follower never observed leader 3")
		}
	}
	if left := memberReachDropAfter() - time.Since(run.failingSince); left <= 0 {
		t.Fatalf("the follower observed the new leader %s past the floor: the test overran its own timing, not a product failure", -left)
	}
	c.lead(3)
	if !agent.connected(memberReachDropAfter() + 2*time.Second) {
		t.Fatal("the relayed agent session was ended during the election; the relay should have moved it to the new leader")
	}
	if n := follower.forward.agents.relay.Count(); n != 1 {
		t.Fatalf("the follower relays %d agent sessions after the election, want 1", n)
	}
	waitReadyz(t, follower, http.StatusOK, "", 20*time.Second)
}

// If a probe to the dead leader is already in flight when the follower
// observes the new leader, that probe's failure returning after the floor must
// not record a down verdict for the superseded leader or drop the relayed
// agent sessions that the relay is moving to the new leader (GWKS-878).
func TestNewLeaderObservedDuringInFlightProbeDoesNotDropRelayedSessions(t *testing.T) {
	c := newForwardCluster(t, 2, 3)
	follower := c.members[2]
	var probeCount atomic.Int32
	inFlight := make(chan struct{})
	release := make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cert := c.certificate("member-9", 19)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != memberReachPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch probeCount.Add(1) {
		case 1:
			w.WriteHeader(http.StatusNoContent)
		case 2:
			// First failure starts the failing run immediately (403 is
			// unrefused, so the second failure would mark the route down
			// immediately).
			w.Header().Set(businessRefusalHeader, refusalPeerNotAdmitted)
			w.WriteHeader(http.StatusForbidden)
		default:
			// Hold the second failing probe in flight until the test has
			// observed the new leader and crossed memberReachDropAfter.
			select {
			case <-inFlight:
			default:
				close(inFlight)
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.Header().Set(businessRefusalHeader, refusalPeerNotAdmitted)
			w.WriteHeader(http.StatusForbidden)
		}
	})}
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: c.pool, MinVersion: tls.VersionTLS13}
	go func() { _ = srv.Serve(tls.NewListener(ln, tlsCfg)) }()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		_ = srv.Close()
	})
	follower.forward.SetMemberRoute(9, ln.Addr().String())
	leader := &fakeLeaderSessions{}
	relayAgentsThrough(follower, leader)
	c.lead(9)
	agent, _ := dialAgent(t, follower)
	run := waitFailingRun(t, follower, 9)
	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		t.Fatal("second failing probe to old leader never started")
	}
	// Observe new leader 3 while probe #2 to old leader 9 is still in flight
	// and before memberReachDropAfter elapses.
	c.lead(3)
	if left := memberReachDropAfter() - time.Since(run.failingSince); left > 0 {
		time.Sleep(left + 100*time.Millisecond)
	}
	close(release)
	if !agent.connected(2 * time.Second) {
		t.Fatal("a probe to the superseded leader finishing after the floor ended the relayed agent session")
	}
	if n := follower.forward.agents.relay.Count(); n != 1 {
		t.Fatalf("the follower relays %d agent sessions after the election, want 1", n)
	}
	waitReadyz(t, follower, http.StatusOK, "", 20*time.Second)
}
