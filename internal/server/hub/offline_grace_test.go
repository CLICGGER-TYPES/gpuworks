package hub

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// fakeObservations is a member's leader observation the test moves by hand.
type fakeObservations struct {
	mu      sync.Mutex
	started uint64
	latest  uint64
	self    bool
}

func (o *fakeObservations) Started() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.started
}

func (o *fakeObservations) Latest() (uint64, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.latest, o.self
}

// observe records one observation, started and answered now.
func (o *fakeObservations) observe(self bool) {
	o.answer(o.start(), self)
}

// start begins an attempt and returns its number, as observeLeaderOnce
// numbers each attempt when it begins.
func (o *fakeObservations) start() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.started++
	return o.started
}

// answer records attempt seq's successful answer. An attempt that fails is
// started and never answered: Latest keeps the last success.
func (o *fakeObservations) answer(seq uint64, self bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.latest, o.self = seq, self
}

// graceClock is the hub's clock in these tests: the expiry scan runs by
// hand (writeDueOffline) at the times the test sets.
type graceClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *graceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *graceClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *graceClock) advanceTo(at time.Time) {
	c.mu.Lock()
	if at.After(c.now) {
		c.now = at
	}
	c.mu.Unlock()
}

// graceMember is a leader's hub with the reconnect grace on, its agents
// attached through the leader's own in-process relay, the path a
// three-member test cluster took.
type graceMember struct {
	h     *Hub
	obs   *fakeObservations
	clock *graceClock
	uuid  string
	token string
	srv   *httptest.Server
}

func newGraceMember(t *testing.T, grace time.Duration) *graceMember {
	t.Helper()
	h := newTestHub(t)
	m := &graceMember{h: h, obs: &fakeObservations{}, clock: &graceClock{now: time.Now()}}
	// The grace and the gateway's wait read the same clock: the end recorded
	// as last-seen is measured against it (Reconnecting).
	h.now = m.clock.Now
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: grace, Observations: m.obs})
	m.uuid, m.token = newTestNode(t, h.store)
	attach := func(_ context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
		return h.RelayInProcess(lane, sessionID, remote), 1, true, nil
	}
	relay := NewAgentRelay(nil, attach, func() (uint64, bool) { return 1, true })
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { relay.ServeWS(w, req, "198.51.100.7:4242") }))
	// The heartbeat queue records the end as the node's last-seen time; the
	// expiry scan runs by hand.
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan struct{})
	go func() { defer close(queued); h.touchQ.run(ctx) }()
	t.Cleanup(func() { relay.Close(); m.srv.Close(); h.StopSessions(); cancel(); <-queued })
	return m
}

// connect attaches the agent and returns a function that drops its
// connection and waits until its session left the table.
func (m *graceMember) connect(t *testing.T) (drop func()) {
	t.Helper()
	return m.connectAt(t, m.srv.URL)
}

// connectAt is connect through the entry at baseURL.
func (m *graceMember) connectAt(t *testing.T, baseURL string) (drop func()) {
	t.Helper()
	ctrl, _, synced := dialCtrlLaneAt(t, baseURL, m.token, nil)
	<-synced
	// register writes last_seen_at using real time.Now(); keep the test clock
	// at or after that registration instant so a subsequent disconnect's
	// endedAt is not artificially older than the session's own online write.
	m.clock.advanceTo(time.Now().Add(time.Millisecond))
	s := m.h.session(m.uuid)
	if s == nil {
		t.Fatal("no session")
	}
	return func() {
		_ = ctrl.Close()
		waitFor(t, sessionEndWait, func() bool { return m.h.session(m.uuid) == nil && m.fenced() }, "the session to leave the table")
		if reason := s.endedFor(); reason != retireSessionClosed {
			t.Fatalf("the session ended as %q, want %q (sessions now: %v)", reason, retireSessionClosed, m.h.session(m.uuid) != nil)
		}
	}
}

// fenced reports whether the node's record, if any, may be claimed.
func (m *graceMember) fenced() bool {
	m.h.offline.mu.Lock()
	defer m.h.offline.mu.Unlock()
	rec := m.h.offline.pending[m.uuid]
	return rec == nil || rec.fenced
}

func (m *graceMember) pending() bool {
	m.h.offline.mu.Lock()
	defer m.h.offline.mu.Unlock()
	return m.h.offline.pending[m.uuid] != nil
}

func (m *graceMember) node(t *testing.T) *store.Node {
	t.Helper()
	n, err := m.h.store.NodeByUUID(m.uuid)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The network between an agent and the leader is cut: the leader judges the
// connection dead first, and the agent registers again through another
// member a few seconds later, as on a three-member test cluster. Within the
// reconnect grace the node is never written offline (ADR 0110 decision 12,
// GWKS-786). Before the grace the leader wrote it offline as soon as the
// session ended.
//
//	go test ./internal/server/hub -count=1 -run '^TestAnAgentBackWithinTheReconnectGraceIsNeverWrittenOffline$'
func TestAnAgentBackWithinTheReconnectGraceIsNeverWrittenOffline(t *testing.T) {
	m := newGraceMember(t, 20*time.Second)
	writes := watchNodeOffline(t, m.h.store, m.uuid)
	drop := m.connect(t)
	drop()
	m.clock.advance(5 * time.Second)
	m.obs.observe(true)
	m.h.writeDueOffline()
	writes.none(t)
	if !m.h.Reconnecting(m.uuid) {
		t.Fatal("the gateway does not wait for the node during the grace")
	}

	// The agent registers again through another relay in the same process.
	m.connectAt(t, m.newEntry(t).URL)
	if m.pending() {
		t.Fatal("the registration left the offline write pending")
	}
	m.clock.advance(time.Minute)
	m.obs.observe(true)
	m.h.writeDueOffline()
	m.obs.observe(true)
	m.h.writeDueOffline()
	writes.none(t)
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("the node is %s after the agent came back", n.State)
	}
}

// An agent that does not come back is written offline once the grace ran
// out and an observation started after it saw this member leading; its
// last-seen time is the end, the same as an offline write at the end, so
// failover counts from there (ADR 0110 decision 12.5).
//
//	go test ./internal/server/hub -count=1 -run '^TestAnAgentGoneIsWrittenOfflineAfterTheReconnectGrace$'
func TestAnAgentGoneIsWrittenOfflineAfterTheReconnectGrace(t *testing.T) {
	const grace = 20 * time.Second
	m := newGraceMember(t, grace)
	drop := m.connect(t)
	ended := m.clock.Now()
	drop()
	waitFor(t, sessionEndWait, func() bool {
		n := m.node(t)
		return n.LastSeenAt != nil && n.LastSeenAt.Equal(ended)
	}, "the end to become the node's last-seen time")

	m.clock.advance(grace - time.Second)
	m.obs.observe(true)
	m.h.writeDueOffline()
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("the node was written %s before the grace ran out", n.State)
	}
	m.clock.advance(time.Second)
	m.h.writeDueOffline() // due: notes the observations started so far
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatal("the node was written offline on an observation started before the deadline")
	}
	m.obs.observe(true)
	m.h.writeDueOffline()
	n := m.node(t)
	if n.State != store.NodeStateOffline {
		t.Fatalf("the node is %s after the grace and an observation of this member leading", n.State)
	}
	if n.LastSeenAt == nil || !n.LastSeenAt.Equal(ended) {
		t.Fatalf("the offline node's last-seen time is %v, want the end %v", n.LastSeenAt, ended)
	}
	if m.pending() {
		t.Fatal("a record is left after the write")
	}
}

// A member that no longer leads by the time the grace runs out does not
// write: the node belongs to the new leader, and the stale sweep has an
// agent that really vanished (ADR 0110 decision 12.6).
//
//	go test ./internal/server/hub -count=1 -run '^TestAnOfflineWriteIsDroppedWhenThisMemberNoLongerLeads$'
func TestAnOfflineWriteIsDroppedWhenThisMemberNoLongerLeads(t *testing.T) {
	m := newGraceMember(t, 20*time.Second)
	writes := watchNodeOffline(t, m.h.store, m.uuid)
	drop := m.connect(t)
	drop()
	m.clock.advance(20 * time.Second)
	m.h.writeDueOffline()
	m.obs.observe(false)
	m.h.writeDueOffline()
	writes.none(t)
	if m.pending() {
		t.Fatal("the record outlived the observation of another member leading")
	}
}

// With no observation answered since the deadline the member does not know
// who leads, which is not the same as knowing that another member does: the
// record waits, however long, and the node is written offline once an
// observation started after the deadline sees this member leading. Before
// GWKS-981 the record was dropped Stretch(3 s) past the deadline as if this
// member no longer led, and an agent gone for good stayed online until the
// stale sweep.
//
//	go test ./internal/server/hub -count=1 -run '^TestAnOfflineWriteWaitsForAnObservationThatAnswers$'
func TestAnOfflineWriteWaitsForAnObservationThatAnswers(t *testing.T) {
	m := newGraceMember(t, 20*time.Second)
	writes := watchNodeOffline(t, m.h.store, m.uuid)
	drop := m.connect(t)
	ended := m.clock.Now()
	drop()
	m.clock.advance(20 * time.Second)
	m.h.writeDueOffline() // due: notes the observations started so far
	for range 5 {
		m.obs.start() // attempts that fail: never answered
		m.clock.advance(time.Minute)
		m.h.writeDueOffline()
	}
	writes.none(t)
	if !m.pending() {
		t.Fatal("the record was dropped with no observation answered since the deadline")
	}
	m.obs.observe(true)
	m.h.writeDueOffline()
	n := m.node(t)
	if n.State != store.NodeStateOffline {
		t.Fatalf("the node is %s after an observation of this member leading", n.State)
	}
	if n.LastSeenAt == nil || !n.LastSeenAt.Equal(ended) {
		t.Fatalf("the offline node's last-seen time is %v, want the end %v", n.LastSeenAt, ended)
	}
	if m.pending() {
		t.Fatal("a record is left after the write")
	}

	// The same long wait ending in an observation of another member leading
	// drops the record unwritten.
	other := newGraceMember(t, 20*time.Second)
	otherWrites := watchNodeOffline(t, other.h.store, other.uuid)
	otherDrop := other.connect(t)
	otherDrop()
	other.clock.advance(20 * time.Second)
	other.h.writeDueOffline()
	for range 5 {
		other.obs.start()
		other.clock.advance(time.Minute)
		other.h.writeDueOffline()
	}
	if !other.pending() {
		t.Fatal("the record was dropped before any observation answered")
	}
	other.obs.observe(false)
	other.h.writeDueOffline()
	otherWrites.none(t)
	if other.pending() {
		t.Fatal("the record outlived the observation of another member leading")
	}
}

// Only a hub given the grace defers offline writes: a single server, and a
// cluster member that never serves the member route, write at the end.
//
//	go test ./internal/server/hub -count=1 -run '^TestOnlyAHubGivenTheGraceDefersOfflineWrites$'
func TestOnlyAHubGivenTheGraceDefersOfflineWrites(t *testing.T) {
	h := newTestHub(t)
	if h.DefersOfflineWrites() {
		t.Fatal("a hub never given the grace defers offline writes")
	}
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: 20 * time.Second, Observations: &fakeObservations{}})
	if !h.DefersOfflineWrites() {
		t.Fatal("a hub given the grace does not say so")
	}
}

// Which ends wait out the grace: only a direct session's connection ending.
// The member route keeps the node (decision 11) and places nothing; a
// server_dial session, revoked and a write timeout are due at the end.
//
//	go test ./internal/server/hub -count=1 -run '^TestOnlyADirectConnectionEndWaitsOutTheGrace$'
func TestOnlyADirectConnectionEndWaitsOutTheGrace(t *testing.T) {
	g := offlineGrace{cfg: ReconnectGraceConfig{Grace: time.Minute}}
	for _, tc := range []struct {
		path   sessionPath
		reason string
		want   time.Duration
	}{
		{sessionPath{}, retireSessionClosed, time.Minute},
		{sessionPath{}, endCtrlWriteFailed, time.Minute},
		{sessionPath{}, endCtrlWriteTimeout, 0},
		{sessionPath{}, endRevoked, 0},
		{sessionPath{serverDial: true}, retireSessionClosed, 0},
		{sessionPath{memberRoute: true}, endRevoked, 0},
	} {
		s := &Session{path: tc.path}
		if got := g.graceFor(s, tc.reason); got != tc.want {
			t.Errorf("%+v %s: grace %s, want %s", tc.path, tc.reason, got, tc.want)
		}
	}
	if got := (&offlineGrace{}).graceFor(&Session{}, retireSessionClosed); got != 0 {
		t.Errorf("a single server waits %s", got)
	}
	if got := ReconnectGrace(func(d time.Duration) time.Duration { return d }); got != 20*time.Second {
		t.Errorf("the grace on an unstretched tier is %s, want 20s", got)
	}
}

// A thousand agents lost at once (an entry failing) are written in batches
// of at most nodeQueueBatchMax, one transaction each, not one per node.
//
//	go test ./internal/server/hub -count=1 -run '^TestDueOfflineWritesAreBatched$'
func TestDueOfflineWritesAreBatched(t *testing.T) {
	h := newTestHub(t)
	obs := &fakeObservations{}
	clock := &graceClock{now: time.Now().Add(time.Hour)}
	h.now = clock.Now
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: time.Second, Observations: obs})
	// Each write is one SetNodesOfflineAt call, one transaction.
	var writes []int
	h.offline.write = func(lastSeen map[string]time.Time) ([]string, error) {
		writes = append(writes, len(lastSeen))
		return h.store.SetNodesOfflineAt(lastSeen)
	}
	const nodes = 1000
	for i := range nodes {
		n, _, err := h.store.CreateNodePending(fmt.Sprintf("n%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.SetNodeState(n.UUID, store.NodeStateOnline); err != nil {
			t.Fatal(err)
		}
		h.mu.Lock()
		rec := h.offline.placeLocked(&Session{NodeUUID: n.UUID}, clock.Now(), time.Second)
		h.mu.Unlock()
		h.offline.markFenced(n.UUID, rec, func() {})
	}
	clock.advance(time.Second)
	h.writeDueOffline() // due: notes the observations started so far
	obs.observe(true)
	if n := h.writeDueOfflineBatch(); n != nodeQueueBatchMax {
		t.Fatalf("one write took %d nodes, want a batch of %d", n, nodeQueueBatchMax)
	}
	h.writeDueOffline()
	h.offline.mu.Lock()
	left := len(h.offline.pending)
	h.offline.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d records left after the scan", left)
	}
	if want := (nodes + nodeQueueBatchMax - 1) / nodeQueueBatchMax; len(writes) != want {
		t.Fatalf("the scan wrote %d transactions (%v), want %d of at most %d nodes", len(writes), writes, want, nodeQueueBatchMax)
	}
	for _, n := range writes {
		if n > nodeQueueBatchMax {
			t.Fatalf("one transaction wrote %d nodes (%v), more than %d", n, writes, nodeQueueBatchMax)
		}
	}
	all, err := h.store.ListNodes()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range all {
		if n.State != store.NodeStateOffline {
			t.Fatalf("node %s is %s after the scan", n.Name, n.State)
		}
	}
}

// A record is claimed only once its owner fenced its reports: a status
// report validated before the end writes online, and must land before the
// offline write, as deregister ordered them before the grace.
//
//	go test ./internal/server/hub -count=1 -run '^TestTheScanWaitsForTheOwnerToFenceItsReports$'
func TestTheScanWaitsForTheOwnerToFenceItsReports(t *testing.T) {
	obs := &fakeObservations{}
	g := offlineGrace{cfg: ReconnectGraceConfig{Grace: time.Second, Observations: obs}}
	at := time.Unix(100, 0)
	rec := g.placeLocked(&Session{NodeUUID: "n1"}, at, 0)
	none := func(string) bool { return false }
	for range 2 {
		obs.observe(true)
		if claimed, _ := g.claimDue(at.Add(time.Minute), nodeQueueBatchMax, none); len(claimed) != 0 {
			t.Fatal("the scan claimed a record whose owner had not fenced its reports")
		}
	}
	g.markFenced("n1", rec, func() {})
	g.claimDue(at.Add(time.Minute), nodeQueueBatchMax, none) // due: notes the observations so far
	obs.observe(true)
	if claimed, _ := g.claimDue(at.Add(time.Minute), nodeQueueBatchMax, none); claimed["n1"] != rec {
		t.Fatal("the fenced record was not claimed after an observation of this member leading")
	}
}

// Only an observation that started after the deadline counts: one answered
// before it, a failed attempt, and one that started before the deadline and
// answers after it all say nothing about who leads now (ADR 0110 decision
// 12.6).
//
//	go test ./internal/server/hub -count=1 -run '^TestOnlyAnObservationStartedAfterTheDeadlineCounts$'
func TestOnlyAnObservationStartedAfterTheDeadlineCounts(t *testing.T) {
	obs := &fakeObservations{}
	g := offlineGrace{cfg: ReconnectGraceConfig{Grace: time.Second, Observations: obs}}
	at := time.Unix(100, 0)
	none := func(string) bool { return false }
	rec := g.placeLocked(&Session{NodeUUID: "n1"}, at, time.Second)
	g.markFenced("n1", rec, func() {})
	obs.observe(true)         // answered before the deadline
	straddling := obs.start() // starts before the deadline
	due := at.Add(time.Second)
	if claimed, _ := g.claimDue(due, nodeQueueBatchMax, none); len(claimed) != 0 {
		t.Fatal("the first due scan claimed on an observation answered before the deadline")
	}
	obs.start() // fails: never answered
	if claimed, _ := g.claimDue(due.Add(time.Second), nodeQueueBatchMax, none); len(claimed) != 0 {
		t.Fatal("the scan claimed with no observation started after the deadline")
	}
	obs.answer(straddling, true) // answers after the deadline
	if claimed, _ := g.claimDue(due.Add(2*time.Second), nodeQueueBatchMax, none); len(claimed) != 0 {
		t.Fatal("the scan claimed on an observation that started before the deadline")
	}
	obs.observe(true)
	if claimed, _ := g.claimDue(due.Add(2*time.Second), nodeQueueBatchMax, none); claimed["n1"] != rec {
		t.Fatal("an observation started after the deadline that saw this member leading did not count")
	}
}
