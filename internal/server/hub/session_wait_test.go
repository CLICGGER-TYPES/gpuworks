package hub

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// parkSignal makes h report every waiter about to block; the returned function
// returns once one has parked at site. A test then acts on a parked waiter, so
// it exercises the wake-up path rather than a lucky schedule. Set it before the
// waiter starts.
func parkSignal(t *testing.T, h *Hub) func(site string) {
	t.Helper()
	ch := make(chan string, 64)
	h.waits.parkedHook = func(site string) {
		select {
		case ch <- site:
		default:
		}
	}
	return func(site string) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case got := <-ch:
				if got == site {
					return
				}
			case <-deadline:
				t.Fatalf("no waiter parked at %q", site)
			}
		}
	}
}

// registeredSession builds a session for uuid over a fresh yamux pair and
// registers it, as an agent's ctrl handshake would. The returned peer end is
// closed with the test.
func registeredSession(t *testing.T, h *Hub, uuid string) *Session {
	t.Helper()
	ysess, _ := yamuxPairData(t)
	ctrl, ctrlPeer := net.Pipe()
	t.Cleanup(func() { _ = ctrlPeer.Close() })
	sess := newSession(h, ysess, ctrl)
	sess.NodeUUID = uuid
	h.register(sess)
	t.Cleanup(func() {
		h.deregister(sess)
		sess.End(endRevoked)
	})
	return sess
}

// newDetachedSession builds, without registering, a session that once had a
// data lane and lost it: a data-plane open on it waits in awaitDataLane
// instead of riding ctrl.
func newDetachedSession(t *testing.T, h *Hub, uuid string) *Session {
	t.Helper()
	ysess, _ := yamuxPairData(t)
	ctrl, ctrlPeer := net.Pipe()
	t.Cleanup(func() { _ = ctrlPeer.Close() })
	sess := newSession(h, ysess, ctrl)
	sess.NodeUUID = uuid
	data, _ := yamuxPairData(t)
	sess.attachData(data)
	_ = data.Close()
	waitState(t, sess, "detached")
	return sess
}

// detachedSession registers such a session, as an agent's ctrl handshake
// would.
func detachedSession(t *testing.T, h *Hub, uuid string) *Session {
	t.Helper()
	sess := newDetachedSession(t, h, uuid)
	h.register(sess)
	t.Cleanup(func() {
		h.deregister(sess)
		sess.End(endRevoked)
	})
	return sess
}

// TestOpenTunnel_OpensOnReplacementSession: a tunnel waiting on a detached
// data lane of a session the agent replaces must open on the node's next
// session (which carries it on ctrl until its own data lane attaches) rather
// than failing with "ctrl session closed".
func TestOpenTunnel_OpensOnReplacementSession(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)

	old := detachedSession(t, h, uuid)
	parked := parkSignal(t, h)

	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := h.OpenTunnel(context.Background(), uuid, "127.0.0.1:30000")
		done <- result{conn, err}
	}()
	// The waiter is parked in awaitDataLane, so the wake-up under test is the
	// replacement rather than a lucky race.
	parked(waitSiteDataLane)

	replacement := registeredSession(t, h, uuid)
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("OpenTunnel after session replacement: %v", r.err)
		}
		_ = r.conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("OpenTunnel never opened on the replacement session")
	}
	if got := replacement.CtrlDataPlaneStreamCount(); got != 1 {
		t.Fatalf("replacement session ctrl data-plane streams = %d, want 1", got)
	}
	if got := old.CtrlDataPlaneStreamCount(); got != 0 {
		t.Fatalf("replaced session ctrl data-plane streams = %d, want 0", got)
	}
}

// TestOpenTunnel_WaitsForFirstSession: a request that arrives in the window
// between an agent's disconnect and its next registration (its node still seen
// moments ago) waits for that session and opens on it, instead of failing with
// "node not connected" at once.
func TestOpenTunnel_WaitsForFirstSession(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	if err := h.store.TouchNodesAt(map[string]time.Time{uuid: time.Now()}); err != nil {
		t.Fatal(err)
	}

	type result struct {
		conn net.Conn
		err  error
	}
	parked := parkSignal(t, h)
	done := make(chan result, 1)
	go func() {
		conn, err := h.OpenTunnel(context.Background(), uuid, "127.0.0.1:30000")
		done <- result{conn, err}
	}()
	parked(waitSiteSession)
	replacement := registeredSession(t, h, uuid)

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("OpenTunnel while the agent re-registers: %v", r.err)
		}
		_ = r.conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("OpenTunnel never opened on the node's next session")
	}
	if got := replacement.CtrlDataPlaneStreamCount(); got != 1 {
		t.Fatalf("new session ctrl data-plane streams = %d, want 1", got)
	}
}

// TestOpenTunnel_StaleNodeAnswersAtOnce: a node with no session that has not
// been seen recently is refused immediately, as before — the node-scoped wait
// exists for a reconnect, not for a node that is really down.
func TestOpenTunnel_StaleNodeAnswersAtOnce(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	old := time.Now().Add(-time.Minute)
	if err := h.store.TouchNodesAt(map[string]time.Time{uuid: old}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	conn, err := h.OpenTunnel(context.Background(), uuid, "127.0.0.1:30000")
	if conn != nil || err == nil {
		t.Fatalf("OpenTunnel for a stale node = (%v, %v), want an error", conn, err)
	}
	if !strings.Contains(err.Error(), "node not connected") {
		t.Fatalf("err = %v, want the unchanged node-not-connected answer", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stale node took %v to be refused, want at once", elapsed)
	}
}

// TestOpenTunnel_FreshNodeWaitsThenFailsTyped: a node seen moments ago (its
// agent reconnecting) is waited for, but nothing registers, so the request
// ends with the retryable data-lane error after the wait budget — bounded by
// it rather than hanging.
func TestOpenTunnel_FreshNodeWaitsThenFailsTyped(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	if err := h.store.TouchNodesAt(map[string]time.Time{uuid: time.Now()}); err != nil {
		t.Fatal(err)
	}
	h.waits.tunnelBudget = 150 * time.Millisecond

	start := time.Now()
	_, err := h.OpenTunnel(context.Background(), uuid, "127.0.0.1:30000")
	elapsed := time.Since(start)
	if !errors.Is(err, ErrDataLaneUnavailable) {
		t.Fatalf("err = %v, want ErrDataLaneUnavailable", err)
	}
	if elapsed < h.waits.tunnelBudget {
		t.Fatalf("wait took %v, want at least the %v budget", elapsed, h.waits.tunnelBudget)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("wait took %v, want bounded by the budget", elapsed)
	}

	// The caller's context still cuts the wait short.
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = h.OpenTunnel(ctx, uuid, "127.0.0.1:30000")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ctx deadline took %v to be observed, want well under the budget", elapsed)
	}
}

// TestOpenTunnel_ReplacementThatDiesFailsTyped: the replacement session closes
// too and no further one comes, so there is nothing left to open on. The
// request waits for the node within the same budget and then ends with the
// typed data-lane error; it does not hang.
func TestOpenTunnel_ReplacementThatDiesFailsTyped(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	h.waits.tunnelBudget = 200 * time.Millisecond

	old := detachedSession(t, h, uuid)
	parked := parkSignal(t, h)

	done := make(chan error, 1)
	go func() {
		_, err := h.OpenTunnel(context.Background(), uuid, "127.0.0.1:30000")
		done <- err
	}()
	parked(waitSiteDataLane)

	// A replacement that is already dead on arrival: registered, detached and
	// closed. Whichever order the waiter observes it in, it has nothing to open
	// on, so the answer is the typed error.
	replacement := newDetachedSession(t, h, uuid)
	h.register(replacement)
	replacement.End(endRevoked)
	t.Cleanup(func() {
		h.deregister(replacement)
	})

	select {
	case err := <-done:
		if !errors.Is(err, ErrDataLaneUnavailable) {
			t.Fatalf("err = %v, want ErrDataLaneUnavailable", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OpenTunnel hung after the replacement session died")
	}
	if old.CtrlDataPlaneStreamCount() != 0 {
		t.Fatal("the replaced session must never carry a data-plane stream")
	}
}

// TestDataLaneRoute_CtrlCloseReportsDistinctCause keeps the session-level
// semantics unchanged but makes the closed-session cause distinguishable: the
// hub uses it to look for the node's next session.
func TestDataLaneRoute_CtrlCloseReportsDistinctCause(t *testing.T) {
	h := newTestHub(t)
	sess := detachedSession(t, h, "distinct-cause-node")
	parked := parkSignal(t, h)

	done := make(chan error, 1)
	go func() {
		_, _, err := sess.dataLaneRoute(context.Background(), proto.StreamTunnel)
		done <- err
	}()
	parked(waitSiteDataLane)
	sess.End(retireSessionClosed)

	select {
	case err := <-done:
		if !errors.Is(err, ErrDataLaneUnavailable) || !errors.Is(err, errCtrlSessionClosed) {
			t.Fatalf("err = %v, want ErrDataLaneUnavailable wrapping errCtrlSessionClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctrl close never woke the waiter")
	}
}

// TestOpenTunnel_WaitsAcrossDeregisterThenRegister: the usual reconnect order
// is the agent's ctrl connection dying first — the hub deregisters its session
// and the table is empty for a while — and the new session registering later.
// A tunnel waiting on the old session's detached lane must ride that gap and
// open on the new session, not answer "node not connected" in between.
func TestOpenTunnel_WaitsAcrossDeregisterThenRegister(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	if err := h.store.TouchNodesAt(map[string]time.Time{uuid: time.Now()}); err != nil {
		t.Fatal(err)
	}
	old := detachedSession(t, h, uuid)
	parked := parkSignal(t, h)

	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := h.OpenTunnel(context.Background(), uuid, "127.0.0.1:30000")
		done <- result{conn, err}
	}()
	parked(waitSiteDataLane)
	h.deregister(old)
	old.End(endRevoked)
	// The waiter is now parked on the node, with no session in the table.
	parked(waitSiteSession)
	replacement := registeredSession(t, h, uuid)

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("OpenTunnel across deregister then register: %v", r.err)
		}
		_ = r.conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("OpenTunnel never opened on the node's next session")
	}
	if got := replacement.CtrlDataPlaneStreamCount(); got != 1 {
		t.Fatalf("new session ctrl data-plane streams = %d, want 1", got)
	}
}

// Reconnecting is the test the gateway asks before it routes to a node with no
// session: the same one OpenTunnel's wait uses. A node seen within the window
// is reconnecting; one gone longer, one that never reported, and one with a
// session are not.
func TestReconnectingMatchesTheTunnelWait(t *testing.T) {
	h := newTestHub(t)
	fresh, _ := newTestNode(t, h.store)
	stale, _ := newTestNode(t, h.store)
	never, _ := newTestNode(t, h.store)
	live, _ := newTestNode(t, h.store)
	now := time.Now()
	if err := h.store.TouchNodesAt(map[string]time.Time{fresh: now.Add(-time.Second), stale: now.Add(-time.Minute), live: now}); err != nil {
		t.Fatal(err)
	}
	registeredSession(t, h, live)
	for _, tc := range []struct {
		name, uuid string
		want       bool
	}{
		{"seen a second ago, no session", fresh, true},
		{"gone a minute, no session", stale, false},
		{"never reported", never, false},
		{"connected", live, false},
	} {
		if got := h.Reconnecting(tc.uuid); got != tc.want {
			t.Errorf("%s: Reconnecting = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Reconnecting keeps its answer for reconnectingAnswerTTL, so a deployment
// whose node is gone does not read the node's row on every request; past the
// TTL it reads again.
func TestReconnectingKeepsItsAnswerBriefly(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	clock := time.Now()
	h.now = func() time.Time { return clock }
	if err := h.store.TouchNodesAt(map[string]time.Time{uuid: clock.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if h.Reconnecting(uuid) {
		t.Fatal("a node gone a minute is reconnecting")
	}
	// The row now says it was seen a second ago; within the TTL the answer
	// is the kept one, past it the row is read again.
	if err := h.store.TouchNodesAt(map[string]time.Time{uuid: clock.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	if h.Reconnecting(uuid) {
		t.Fatal("the answer was not kept within the TTL")
	}
	clock = clock.Add(reconnectingAnswerTTL)
	if !h.Reconnecting(uuid) {
		t.Fatal("past the TTL the row was not read again")
	}
}

// A node's kept answer does not outlive a change of its session: an agent
// that registers (and so writes its heartbeat) and drops again within the TTL
// is reconnecting at once, as OpenTunnel's wait sees it, not the kept "gone".
func TestReconnectingForgetsItsAnswerWhenTheSessionChanges(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	if err := h.store.TouchNodesAt(map[string]time.Time{uuid: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if h.Reconnecting(uuid) {
		t.Fatal("a node gone a minute is reconnecting")
	}
	sess := registeredSession(t, h, uuid) // registering writes last_seen_at
	h.deregister(sess)
	if !h.Reconnecting(uuid) {
		t.Fatal("a node whose agent just registered and dropped is not reconnecting: the kept answer outlived the session change")
	}
}

// Sweeping expired answers happens at most once a TTL, not on every miss.
func TestReconnectingAnswersSweepAtMostOnceATTL(t *testing.T) {
	var a reconnectingAnswers
	now := time.Now()
	a.put("old", false, now.Add(-2*reconnectingAnswerTTL))
	a.put("first", true, now)
	if _, ok := a.answers["old"]; ok {
		t.Fatal("the first put past the TTL did not sweep")
	}
	a.answers["stale"] = reconnectingAnswer{at: now.Add(-2 * reconnectingAnswerTTL)}
	a.put("second", true, now.Add(time.Millisecond))
	if _, ok := a.answers["stale"]; !ok {
		t.Fatal("a put within a TTL of the last sweep swept again")
	}
	a.put("third", true, now.Add(reconnectingAnswerTTL))
	if _, ok := a.answers["stale"]; ok {
		t.Fatal("a put a TTL after the last sweep did not sweep")
	}
}

// Reconnecting honors active offline reconnect grace (including stretched
// grace windows longer than 30 s) and post-takeover observation start even
// when last_seen_at is old or nil, while returning false once the node is
// genuinely offline (GWKS-988, ADR 0147 decision 5).
func TestReconnectingHonorsOfflineGraceAndStretchedMigrationWindow(t *testing.T) {
	h := newTestHub(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	h.SetClusterClock(func() time.Time { return now })
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: 45 * time.Second})

	uuid, _ := newTestNode(t, h.store)
	// Keep the last heartbeat on the same clock as the observation window.
	// A wall-clock timestamp could look recent even after the grace expires.
	lastSeen := now.Add(-time.Minute)
	if err := h.store.SetNodeStateAt(uuid, store.NodeStateOnline, lastSeen); err != nil {
		t.Fatal(err)
	}
	// An online node with stale last_seen_at is reconnecting
	// for the full stretched migration grace (45 s > 30 s).
	h.NoteObservationStart()
	now = now.Add(35 * time.Second)
	h.recent.clear()
	if !h.Reconnecting(uuid) {
		t.Fatal("online node within 45 s stretched migration grace should be reconnecting")
	}

	// Past the grace window, Reconnecting turns false.
	now = now.Add(15 * time.Second)
	h.recent.clear()
	if h.Reconnecting(uuid) {
		t.Fatal("node past migration grace should not be reconnecting")
	}

	// An active pending offline-grace record keeps Reconnecting true while the
	// node stays online in the store.
	h.offline.mu.Lock()
	h.offline.pending = map[string]*pendingOffline{uuid: {deadline: now.Add(10 * time.Second)}}
	h.offline.mu.Unlock()
	h.recent.clear()
	if !h.Reconnecting(uuid) {
		t.Fatal("online node with pending offline grace record should be reconnecting")
	}

	// Once written offline in the store, Reconnecting is false immediately.
	if err := h.store.SetNodeStateAt(uuid, store.NodeStateOffline, lastSeen); err != nil {
		t.Fatal(err)
	}
	h.recent.clear()
	if h.Reconnecting(uuid) {
		t.Fatal("offline node should not be reconnecting")
	}
}
