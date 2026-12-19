package hub

import (
	"encoding/json"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-747: a follower whose local wall clock lags the leader (e.g. -120s,
// past the 30s skew limit while keeping existing agent sessions) must stamp
// last_seen_at in the leader's UTC clock frame so the leader's stale_nodes
// sweep does not mark live nodes offline prematurely, while deregister still
// marks the node offline cleanly and preserves local grace timing.
func TestSlowFollowerUsesClusterClockForLastSeenAndStaleSweep(t *testing.T) {
	h := newTestHub(t)
	t.Cleanup(h.StopSessions)

	leaderNow := time.Now().UTC().Truncate(time.Millisecond)
	followerClock := &graceClock{now: leaderNow.Add(-2 * time.Minute)}
	leaderClock := &graceClock{now: leaderNow}
	h.now = followerClock.Now
	h.SetClusterClock(leaderClock.Now)

	uuid, _ := newTestNode(t, h.store)
	sess := &Session{hub: h, NodeUUID: uuid, closed: make(chan struct{})}
	h.register(sess)

	// Registration stamped leader UTC time, not the 2-minute-slow follower clock.
	n, err := h.store.NodeByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	if n.State != store.NodeStateOnline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(leaderNow) {
		t.Fatalf("after register: state=%q last_seen_at=%v, want online at %v", n.State, n.LastSeenAt, leaderNow)
	}

	// Heartbeat and status.node on the slow follower stamp leader time.
	followerClock.advance(time.Second)
	leaderClock.advance(time.Second)
	t1 := leaderClock.Now()
	sess.handleHeartbeat()
	batch := h.touchQ.popBatch(nodeQueueBatchMax)
	if err := h.touchQ.applyBatch(batch); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(proto.NodeStatus{Sys: proto.SysInfo{Hostname: "skewed-follower-node"}})
	if err != nil {
		t.Fatal(err)
	}
	sess.handleStatusNode(raw)
	gotUUID, queued, ok := h.statusQ.pop()
	if !ok || gotUUID != uuid {
		t.Fatalf("statusQ pop = (%q, %v), want %q", gotUUID, ok, uuid)
	}
	if err := h.applyQueuedNodeStatus(uuid, queued); err != nil {
		t.Fatal(err)
	}

	// Leader's stale_nodes sweep (90s cutoff against DB/leader UTC clock) must
	// keep the node online despite the follower's local clock being -120s behind.
	if err := h.store.MarkStaleOffline(t.Context(), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	n, err = h.store.NodeByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	if n.State != store.NodeStateOnline || n.Hostname != "skewed-follower-node" || n.LastSeenAt == nil || !n.LastSeenAt.Equal(t1) {
		t.Fatalf("after leader stale sweep: state=%q hostname=%q last_seen_at=%v, want online at %v", n.State, n.Hostname, n.LastSeenAt, t1)
	}

	// Deregister stamps endedAt in leader time, so SetNodesOfflineAt's
	// newer-last_seen_at guard does not skip marking the node offline.
	followerClock.advance(5 * time.Second)
	leaderClock.advance(5 * time.Second)
	endedAt := leaderClock.Now()
	h.deregister(sess)
	n, err = h.store.NodeByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	if n.State != store.NodeStateOffline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(endedAt) {
		t.Fatalf("after deregister: state=%q last_seen_at=%v, want offline at %v", n.State, n.LastSeenAt, endedAt)
	}

	// recentlyOnline on the slow follower compares against clusterClock (5s ago
	// <= 30s window -> true), and turns false once clusterClock advances past
	// nodeRecentlyOnlineWindow.
	followerClock.advance(5 * time.Second)
	leaderClock.advance(5 * time.Second)
	if !h.recentlyOnline(uuid) {
		t.Fatal("recentlyOnline = false 5s after disconnect, want true")
	}
	followerClock.advance(nodeRecentlyOnlineWindow)
	leaderClock.advance(nodeRecentlyOnlineWindow)
	if h.recentlyOnline(uuid) {
		t.Fatal("recentlyOnline = true past window, want false")
	}
}

// Reconnect grace expiry on a skewed follower still measures the local grace
// duration against h.now() while recording endedAt in leader time.
func TestSlowFollowerOfflineGraceDeadlineUsesLocalClock(t *testing.T) {
	h := newTestHub(t)
	t.Cleanup(h.StopSessions)

	leaderNow := time.Now().UTC().Truncate(time.Millisecond)
	followerClock := &graceClock{now: leaderNow.Add(-2 * time.Minute)}
	leaderClock := &graceClock{now: leaderNow}
	h.now = followerClock.Now
	h.SetClusterClock(leaderClock.Now)
	obs := &fakeObservations{}
	obs.observe(true)
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: 10 * time.Second, Observations: obs})

	uuid, _ := newTestNode(t, h.store)
	sess := &Session{hub: h, NodeUUID: uuid, closed: make(chan struct{})}
	h.register(sess)
	h.deregister(sess)

	// Before the 10s local grace passes, nothing is claimed even though leader
	// clock is 2 minutes ahead of followerClock.
	followerClock.advance(5 * time.Second)
	leaderClock.advance(5 * time.Second)
	if wrote := h.writeDueOfflineBatch(); wrote != 0 {
		t.Fatalf("claimed %d offline writes before local grace elapsed, want 0", wrote)
	}

	// After 10s local grace passes and a fresh leader observation answers, the
	// offline write lands with leader-clock endedAt.
	followerClock.advance(6 * time.Second)
	leaderClock.advance(6 * time.Second)
	if wrote := h.writeDueOfflineBatch(); wrote != 0 {
		t.Fatalf("first pass after deadline should record observation attempt, got %d writes", wrote)
	}
	obs.observe(true)
	if wrote := h.writeDueOfflineBatch(); wrote != 1 {
		t.Fatalf("second pass after fresh observation wrote %d, want 1", wrote)
	}
	n, err := h.store.NodeByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	if n.State != store.NodeStateOffline || n.LastSeenAt == nil || !n.LastSeenAt.Equal(leaderNow) {
		t.Fatalf("after grace expiry: state=%q last_seen_at=%v, want offline at %v", n.State, n.LastSeenAt, leaderNow)
	}
}
