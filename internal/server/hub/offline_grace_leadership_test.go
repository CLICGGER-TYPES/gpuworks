package hub

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// fakeLocalLeadership stands in for Store.DatabaseLocalLeadership in hub tests.
type fakeLocalLeadership struct {
	mu      sync.Mutex
	known   bool
	leading bool
	lossSeq uint64
}

func (l *fakeLocalLeadership) read() (known, leading bool, lossSeq uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.known, l.leading, l.lossSeq
}

func (l *fakeLocalLeadership) lose() {
	l.mu.Lock()
	l.known = true
	l.leading = false
	l.lossSeq++
	l.mu.Unlock()
}

func (l *fakeLocalLeadership) lead() {
	l.mu.Lock()
	l.known = true
	l.leading = true
	l.mu.Unlock()
}

// Reproduces the GWKS-1012 window: an agent disconnects on leader A, A's
// leader observation keeps failing while A's eligibility stays valid,
// leadership moves A -> B (agent re-registers on B, advancing last_seen_at),
// and leadership returns to A before the agent's session returns to A. When
// A's leader observation finally recovers and names A, A's local database
// leadership loss has already invalidated the stale pending record: it is
// dropped without calling SetNodesOfflineAt, and the node stays online with
// B's newer last_seen_at (ADR 0110 decision 12.6, GWKS-1012).
//
//	go test ./internal/server/hub -count=1 -run '^TestStaleOfflineRecordIsDroppedWhenLocalLeadershipReturnsAfterLoss$'
func TestStaleOfflineRecordIsDroppedWhenLocalLeadershipReturnsAfterLoss(t *testing.T) {
	const grace = 20 * time.Second
	m := newGraceMember(t, grace)
	local := &fakeLocalLeadership{known: true, leading: true, lossSeq: 1}
	m.h.SetReconnectGrace(ReconnectGraceConfig{
		Grace:           grace,
		Observations:    m.obs,
		LocalLeadership: local.read,
	})
	var writeCalls atomic.Int32
	m.h.offline.write = func(lastSeen map[string]time.Time) ([]string, error) {
		writeCalls.Add(1)
		return m.h.store.SetNodesOfflineAt(lastSeen)
	}
	writes := watchNodeOffline(t, m.h.store, m.uuid)

	// 1. Agent connects to leader A, then disconnects (session_closed).
	drop := m.connect(t)
	ended := m.clock.Now()
	drop()
	waitFor(t, sessionEndWait, func() bool {
		n := m.node(t)
		return n.LastSeenAt != nil && n.LastSeenAt.Equal(ended)
	}, "the end to become the node's last-seen time")

	// 2. Grace runs out; A's leader observation keeps failing while A's
	//    eligibility stays valid, so the record keeps waiting.
	m.clock.advance(grace)
	m.h.writeDueOffline() // due: notes observedBefore
	for range 3 {
		m.obs.start() // failed observation attempt
		m.clock.advance(time.Minute)
		m.h.writeDueOffline()
	}
	if !m.pending() {
		t.Fatal("the record was dropped while A still led with unanswered observations")
	}

	// 3. Leadership moves A -> B; agent re-registers on B, writing online and
	//    advancing last_seen_at.
	local.lose()
	reregisteredAt := ended.Add(5 * time.Minute)
	if err := m.h.store.SetNodeState(m.uuid, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	if err := m.h.store.TouchNodesAt(map[string]time.Time{m.uuid: reregisteredAt}); err != nil {
		t.Fatal(err)
	}

	// 4. Leadership returns to A before A's scan ran and before the agent's
	//    session returns to A; A's leader observation recovers and names A.
	local.lead()
	m.obs.observe(true)
	m.h.writeDueOffline()

	// 5. The stale record was dropped without issuing an offline write; the
	//    node stays online with B's newer last_seen_at.
	if m.pending() {
		t.Fatal("the stale offline record survived a leadership lose-and-regain")
	}
	if got := writeCalls.Load(); got != 0 {
		t.Fatalf("SetNodesOfflineAt was called %d times, want 0", got)
	}
	writes.none(t)
	n := m.node(t)
	if n.State != store.NodeStateOnline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(reregisteredAt) {
		t.Fatalf("node = state %s last_seen_at %v; want online at %v", n.State, n.LastSeenAt, reregisteredAt)
	}
}

// When this member's database node loses leadership before the reconnect grace
// runs out, the pending offline record is cleared immediately on the next scan
// rather than waiting out the grace (ADR 0110 decision 12.6, GWKS-1012).
//
//	go test ./internal/server/hub -count=1 -run '^TestLocalLeadershipLossClearsPendingRecordBeforeDeadline$'
func TestLocalLeadershipLossClearsPendingRecordBeforeDeadline(t *testing.T) {
	const grace = 20 * time.Second
	m := newGraceMember(t, grace)
	local := &fakeLocalLeadership{known: true, leading: true, lossSeq: 1}
	m.h.SetReconnectGrace(ReconnectGraceConfig{
		Grace:           grace,
		Observations:    m.obs,
		LocalLeadership: local.read,
	})
	var writeCalls atomic.Int32
	m.h.offline.write = func(lastSeen map[string]time.Time) ([]string, error) {
		writeCalls.Add(1)
		return m.h.store.SetNodesOfflineAt(lastSeen)
	}
	writes := watchNodeOffline(t, m.h.store, m.uuid)

	drop := m.connect(t)
	drop()
	if !m.pending() {
		t.Fatal("no pending offline record after disconnect")
	}

	// Only 2 s into the 20 s grace, A's local database node loses leadership.
	m.clock.advance(2 * time.Second)
	local.lose()
	m.h.writeDueOffline()

	if m.pending() {
		t.Fatal("the pending offline record was not cleared when local leadership was lost")
	}
	if got := writeCalls.Load(); got != 0 {
		t.Fatalf("SetNodesOfflineAt was called %d times, want 0", got)
	}
	writes.none(t)
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("node is %s, want online", n.State)
	}
}

// syncLogBuffer is a goroutine-safe io.Writer for slog assertions under -race.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Defense-in-depth: even if a stale offline write reaches the store (for
// example after claimDue claimed a record right before leadership moved, or
// without a local-leadership signal), SetNodesOfflineAt refuses to overwrite
// the node whose last_seen_at has already moved past endedAt, keeping it
// online and emitting no offline event (ADR 0110 decision 12.6, GWKS-1012).
//
//	go test ./internal/server/hub -count=1 -run '^TestStaleOfflineWriteInStoreDoesNotOverwriteReregistration$'
func TestStaleOfflineWriteInStoreDoesNotOverwriteReregistration(t *testing.T) {
	const grace = 20 * time.Second
	m := newGraceMember(t, grace)
	var logs syncLogBuffer
	m.h.log = slog.New(slog.NewTextHandler(&logs, nil))
	writes := watchNodeOffline(t, m.h.store, m.uuid)

	drop := m.connect(t)
	ended := m.clock.Now()
	drop()
	waitFor(t, sessionEndWait, func() bool {
		n := m.node(t)
		return n.LastSeenAt != nil && n.LastSeenAt.Equal(ended)
	}, "the end to become the node's last-seen time")

	m.clock.advance(grace)
	m.h.writeDueOffline()
	m.obs.start() // observation fails
	m.clock.advance(time.Minute)
	m.h.writeDueOffline()

	// Another leader registered the agent and advanced last_seen_at.
	reregisteredAt := ended.Add(2 * time.Minute)
	if err := m.h.store.SetNodeState(m.uuid, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	if err := m.h.store.TouchNodesAt(map[string]time.Time{m.uuid: reregisteredAt}); err != nil {
		t.Fatal(err)
	}

	// Leader returns and observation answers self, so SetNodesOfflineAt runs.
	m.obs.observe(true)
	m.h.writeDueOffline()

	if m.pending() {
		t.Fatal("a record is left after the write")
	}
	writes.none(t)
	n := m.node(t)
	if n.State != store.NodeStateOnline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(reregisteredAt) {
		t.Fatalf("node = state %s last_seen_at %v; want online at %v", n.State, n.LastSeenAt, reregisteredAt)
	}
	logged := logs.String()
	if strings.Contains(logged, "node written offline after the reconnect grace") {
		t.Fatalf("skipped node was logged as written offline:\n%s", logged)
	}
	if !strings.Contains(logged, "offline write skipped: node has newer last_seen_at") {
		t.Fatalf("skipped node did not log skip line:\n%s", logged)
	}
}
