package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// newEntry is another relay in the leader's process that attaches agents to
// its hub, as a second entry would.
func (m *graceMember) newEntry(t *testing.T) *httptest.Server {
	t.Helper()
	attach := func(_ context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
		return m.h.RelayInProcess(lane, sessionID, remote), 1, true, nil
	}
	relay := NewAgentRelay(nil, attach, func() (uint64, bool) { return 1, true })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { relay.ServeWS(w, req, "198.51.100.8:4242") }))
	t.Cleanup(func() { relay.Close(); srv.Close() })
	return srv
}

// scan moves the member's clock on by d a second at a time, observing this
// member lead and running the expiry scan each second, as RunNodeQueues and
// the leader observation do.
func (m *graceMember) scan(d time.Duration) {
	for range int(d / time.Second) {
		m.clock.advance(time.Second)
		m.obs.observe(true)
		m.h.writeDueOffline()
	}
}

// cutProxy is a TCP path between an agent and its entry whose two ends can
// be cut apart: the server's end learns of the cut at once, the agent's only
// when the test cuts its side too, as when each end of a broken network
// judges the connection dead on its own keepalive.
type cutProxy struct {
	ln       net.Listener
	upstream string

	mu      sync.Mutex
	clients []net.Conn
	servers []net.Conn
}

func newCutProxy(t *testing.T, upstream string) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{ln: ln, upstream: upstream}
	go p.accept()
	t.Cleanup(func() { _ = ln.Close(); p.cutServerSide(); p.cutClientSide() })
	return p
}

func (p *cutProxy) URL() string { return "http://" + p.ln.Addr().String() }

func (p *cutProxy) accept() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.upstream)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		p.clients, p.servers = append(p.clients, client), append(p.servers, server)
		p.mu.Unlock()
		// Neither copy closes the other side: a cut reaches only the side
		// it is made on.
		go func() { _, _ = io.Copy(server, client) }()
		go func() { _, _ = io.Copy(client, server) }()
	}
}

// cutServerSide closes the server's end of every connection.
func (p *cutProxy) cutServerSide() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.servers {
		_ = c.Close()
	}
}

// cutClientSide closes the agent's end of every connection.
func (p *cutProxy) cutClientSide() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		_ = c.Close()
	}
}

// The two ends of a broken network judge the connection dead at different
// times: the leader first, the agent up to one keepalive interval later, and
// only then does it start its reconnects (1 + 1 + 2 + 4 s at most to the third
// retry). The node is still never written offline when the agent registers
// again within the grace (ADR 0110 decision 12.2).
//
//	go test ./internal/server/hub -count=1 -run '^TestTheLeaderJudgingTheConnectionDeadFirstWritesNoOffline$'
func TestTheLeaderJudgingTheConnectionDeadFirstWritesNoOffline(t *testing.T) {
	m := newGraceMember(t, ReconnectGrace(func(d time.Duration) time.Duration { return d }))
	writes := watchNodeOffline(t, m.h.store, m.uuid)
	proxy := newCutProxy(t, m.srv.Listener.Addr().String())
	agent, _, synced := dialCtrlLaneAt(t, proxy.URL(), m.token, nil)
	<-synced
	s := m.h.session(m.uuid)
	if s == nil {
		t.Fatal("no session")
	}

	proxy.cutServerSide()
	waitFor(t, sessionEndWait, func() bool { return m.h.session(m.uuid) == nil && m.fenced() }, "the session to leave the table")
	if reason := s.endedFor(); reason != retireSessionClosed {
		t.Fatalf("the session ended as %q, want %q", reason, retireSessionClosed)
	}
	if agent.IsClosed() {
		t.Fatal("the agent learned of the end with the leader: the ends were not cut apart")
	}
	m.scan(laneKeepAliveInterval)
	writes.none(t)

	proxy.cutClientSide()
	waitFor(t, sessionEndWait, agent.IsClosed, "the agent to judge its connection dead")
	m.scan(8 * time.Second) // the agent's retries, to the third
	m.connectAt(t, m.newEntry(t).URL)
	if m.pending() {
		t.Fatal("the registration left the offline write pending")
	}
	m.scan(time.Minute)
	writes.none(t)
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("the node is %s after the agent came back", n.State)
	}
}

// During the grace the node's last-seen time is the end, so a replica
// replacement waiting 60 s does not fire inside the grace even when the last
// heartbeat came 50 s before the end; after the offline write it counts from
// the end (ADR 0110 decision 12.5).
//
//	go test ./internal/server/hub -count=1 -run '^TestTheReplacementWaitCountsFromTheEndThroughTheGrace$'
func TestTheReplacementWaitCountsFromTheEndThroughTheGrace(t *testing.T) {
	const after, grace = 60 * time.Second, 20 * time.Second
	m := newGraceMember(t, grace)
	drop := m.connect(t)
	ended := m.clock.Now()
	heartbeat := ended.Add(-50 * time.Second)
	if err := m.h.store.TouchNodesAt(map[string]time.Time{m.uuid: heartbeat}); err != nil {
		t.Fatal(err)
	}
	// Counted from the last heartbeat, the node would be lost 10 s into the
	// grace.
	if !planning.NodeLost(&store.Node{LastSeenAt: &heartbeat}, false, after, ended.Add(10*time.Second)) {
		t.Fatal("the fixture's last heartbeat would not lose the node within the grace")
	}
	drop()
	waitFor(t, sessionEndWait, func() bool {
		n := m.node(t)
		return n.LastSeenAt != nil && n.LastSeenAt.Equal(ended)
	}, "the end to become the node's last-seen time")

	for range int(grace / time.Second) {
		m.scan(time.Second)
		if n := m.node(t); planning.NodeLost(n, m.h.Online(m.uuid), after, m.clock.Now()) {
			t.Fatalf("the node is lost %s after the end, inside the grace (last seen %v)", m.clock.Now().Sub(ended), n.LastSeenAt)
		}
	}
	m.scan(2 * time.Second) // the due scan, then the observation after it
	n := m.node(t)
	if n.State != store.NodeStateOffline {
		t.Fatalf("the node is %s after the grace", n.State)
	}
	if planning.NodeLost(n, false, after, ended.Add(after-time.Second)) || !planning.NodeLost(n, false, after, ended.Add(after)) {
		t.Fatalf("the replacement wait does not count from the end %v (last seen %v)", ended, n.LastSeenAt)
	}
}

// A single server writes offline at the end, as before the grace: no scan
// runs here. An agent back 0–250 ms after its drop ends online: the online
// write lands after the offline write, whichever session the hub saw first.
//
//	go test ./internal/server/hub -count=1 -run '^TestASingleServerQuickReconnectEndsOnline$'
func TestASingleServerQuickReconnectEndsOnline(t *testing.T) {
	h := newTestHub(t)
	uuid, token := newTestNode(t, h.store)
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	t.Cleanup(srv.Close)
	t.Cleanup(h.StopSessions)
	nodeState := func() string {
		n, err := h.store.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		return n.State
	}

	agent, _, synced := dialCtrlLaneWithCaps(t, srv, token, nil)
	<-synced
	_ = agent.Close()
	waitFor(t, sessionEndWait, func() bool { return nodeState() == store.NodeStateOffline }, "the end to write the node offline")

	for _, delay := range []time.Duration{0, 50 * time.Millisecond, 250 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			agent, _, synced := dialCtrlLaneWithCaps(t, srv, token, nil)
			<-synced
			sub := h.store.Bus.Subscribe(1<<10, "node")
			defer sub.Close()
			_ = agent.Close()
			if delay > 0 {
				time.Sleep(delay)
			}
			again, _, synced := dialCtrlLaneWithCaps(t, srv, token, nil)
			<-synced
			// Whatever the old session writes is done once its record is
			// gone: written, or never placed because the new one replaced it.
			waitFor(t, sessionEndWait, func() bool {
				h.offline.mu.Lock()
				defer h.offline.mu.Unlock()
				return len(h.offline.pending) == 0
			}, "the old session's offline write to finish")
			mark := fmt.Sprintf("mark-%s", delay)
			h.store.Bus.Publish(bus.Event{Topic: "node", Key: offlineWatchMark, Reason: mark})
			last := ""
			for done := false; !done; {
				select {
				case e := <-sub.C():
					switch {
					case e.Key == offlineWatchMark && e.Reason == mark:
						done = true
					case e.Key == uuid && strings.HasPrefix(e.Reason, "state:"):
						last = e.Reason
					}
				case <-time.After(sessionEndWait):
					t.Fatal("the node events never drained")
				}
			}
			if n := sub.CoalescedCount(); n != 0 {
				t.Fatalf("%d node events were merged on the bus", n)
			}
			if last != "" && last != "state:"+store.NodeStateOnline {
				t.Fatalf("the last state write was %q: the offline write landed after the registration", last)
			}
			if state := nodeState(); state != store.NodeStateOnline {
				t.Fatalf("the node is %s after the agent came back", state)
			}
			_ = again.Close()
			waitFor(t, sessionEndWait, func() bool { return nodeState() == store.NodeStateOffline }, "the end to write the node offline")
		})
	}
}

// On a single server the ended session writes its node offline itself. An
// agent that registers again while that write is still in flight waits for
// it, so the online write lands last and the node ends online, whichever
// session reached the store first (ADR 0110 decision 12.4). Before the
// record the registration wrote online at once and the late offline write
// left the node offline with its agent connected.
//
//	go test ./internal/server/hub -count=1 -run '^TestASingleServerRegistrationWaitsForTheOfflineWriteInFlight$'
func TestASingleServerRegistrationWaitsForTheOfflineWriteInFlight(t *testing.T) {
	h := newTestHub(t)
	uuid, token := newTestNode(t, h.store)
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	t.Cleanup(srv.Close)
	t.Cleanup(h.StopSessions)
	writing, release := make(chan struct{}), make(chan struct{})
	// Registered after StopSessions, so it runs first: a failure before the
	// release must not leave the held write blocking StopSessions.
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free)
	var held sync.Once
	h.offline.write = func(lastSeen map[string]time.Time) ([]string, error) {
		held.Do(func() { close(writing); <-release })
		return h.store.SetNodesOfflineAt(lastSeen)
	}

	agent, _, synced := dialCtrlLaneWithCaps(t, srv, token, nil)
	<-synced
	_ = agent.Close()
	select {
	case <-writing:
	case <-time.After(sessionEndWait):
		t.Fatal("the ended session never wrote its node offline")
	}
	registered := make(chan struct{})
	go func() {
		defer close(registered)
		_, _, synced := dialCtrlLaneWithCaps(t, srv, token, nil)
		<-synced
	}()
	waitFor(t, sessionEndWait, func() bool { return h.session(uuid) != nil }, "the registration to reach the table")
	select {
	case <-registered:
		t.Fatal("the registration answered before the offline write in flight landed")
	case <-time.After(100 * time.Millisecond):
	}
	free()
	select {
	case <-registered:
	case <-time.After(sessionEndWait):
		t.Fatal("the registration still waits after the offline write landed")
	}
	n, err := h.store.NodeByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	if n.State != store.NodeStateOnline {
		t.Fatalf("the node is %s with its agent connected: the offline write landed after the registration", n.State)
	}
}

// The scan's offline write fails while a registration waits on it: the
// record is dropped, the registration goes on and writes the node online, and
// nothing was written offline (ADR 0110 decision 12.5: the stale sweep has a
// node that does not come back).
//
//	go test ./internal/server/hub -count=1 -run '^TestAFailedOfflineWriteReleasesTheWaitingRegistration$'
func TestAFailedOfflineWriteReleasesTheWaitingRegistration(t *testing.T) {
	m := newGraceMember(t, 20*time.Second)
	writes := watchNodeOffline(t, m.h.store, m.uuid)
	writing, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free) // a failure before the release does not leave the scan blocked
	var attempts atomic.Int32
	m.h.offline.write = func(map[string]time.Time) ([]string, error) {
		if attempts.Add(1) == 1 {
			close(writing)
		}
		<-release
		return nil, errors.New("database is locked")
	}
	drop := m.connect(t)
	drop()
	m.clock.advance(20 * time.Second)
	m.h.writeDueOffline()
	m.obs.observe(true)
	scanned := make(chan struct{})
	go func() { defer close(scanned); m.h.writeDueOffline() }()
	<-writing
	registered := make(chan struct{})
	go func() { defer close(registered); m.connect(t) }()
	waitFor(t, sessionEndWait, func() bool { return m.h.session(m.uuid) != nil }, "the registration to reach the table")
	select {
	case <-registered:
		t.Fatal("the registration answered before the offline write in flight ended")
	case <-time.After(100 * time.Millisecond):
	}
	free()
	<-scanned
	select {
	case <-registered:
	case <-time.After(sessionEndWait):
		t.Fatal("the registration still waits after the offline write failed")
	}
	if m.pending() {
		t.Fatal("a record is left after the failed write")
	}
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("the node is %s after the registration", n.State)
	}
	writes.none(t)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("the offline write was tried %d times, want 1", got)
	}
}
