package hub

import (
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A registration that arrives while the write is in flight waits for it, so
// the online write lands last; ForgetAll leaves a record in flight to its
// writer, so the waiting registration does not hang.
//
//	go test ./internal/server/hub -count=1 -run '^TestARegistrationWaitsForAnOfflineWriteInFlight$'
func TestARegistrationWaitsForAnOfflineWriteInFlight(t *testing.T) {
	var g offlineGrace
	g.cfg.Observations = &fakeObservations{}
	s := &Session{NodeUUID: "n1"}
	at := time.Unix(100, 0)
	rec := g.placeLocked(s, at, 0)
	if rec.writing {
		t.Fatal("a cluster record was claimed by its owner")
	}
	if !g.markFenced("n1", rec, func() {}) {
		t.Fatal("the record was not there to mark")
	}
	g.mu.Lock()
	rec.writing = true // claimed by the scan
	g.mu.Unlock()
	done, _ := g.takeLocked("n1")
	if done == nil {
		t.Fatal("the registration did not wait for the write in flight")
	}
	g.ForgetAll()
	select {
	case <-done:
		t.Fatal("done closed before the write finished")
	default:
	}
	g.finish("n1", rec)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the registration still waits after the write finished")
	}
	if again, had := g.takeLocked("n1"); again != nil || had || len(g.pending) != 0 {
		t.Fatal("a record is left after the write")
	}

	// A record not yet claimed is canceled by the registration, and a
	// session that fences its reports afterwards does not revive it.
	rec = g.placeLocked(s, at, time.Minute)
	if again, had := g.takeLocked("n1"); again != nil || !had {
		t.Fatal("the registration waited for a record not in flight, or found none")
	}
	if g.markFenced("n1", rec, func() { t.Fatal("a canceled record queued its end") }) {
		t.Fatal("a canceled record was marked fenced")
	}
}

// A registration that arrives while the scan writes the node offline waits
// for that write: the online write lands after it, whatever the order, and
// the registration does not answer before (ADR 0110 decision 12.4).
//
//	go test ./internal/server/hub -count=1 -run '^TestARegistrationDuringTheOfflineWriteLandsOnline$'
func TestARegistrationDuringTheOfflineWriteLandsOnline(t *testing.T) {
	m := newGraceMember(t, 20*time.Second)
	writing, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free) // a failure before the release does not leave the scan blocked
	m.h.offline.write = func(lastSeen map[string]time.Time) ([]string, error) {
		close(writing)
		<-release
		return m.h.store.SetNodesOfflineAt(lastSeen)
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
		t.Fatal("the registration answered before the offline write in flight landed")
	case <-time.After(100 * time.Millisecond):
	}
	free()
	<-scanned
	<-registered
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("the node is %s: the offline write landed after the registration", n.State)
	}
}

// A registration drops the end still queued as the node's last-seen time: a
// late heartbeat-queue write must not pull last_seen_at back to the end of
// the session the agent replaced (ADR 0110 decision 12.5).
//
//	go test ./internal/server/hub -count=1 -run '^TestARegistrationDropsTheQueuedEndTime$'
func TestARegistrationDropsTheQueuedEndTime(t *testing.T) {
	h := newTestHub(t)
	clock := &graceClock{now: time.Now()}
	h.now = clock.Now
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: 20 * time.Second, Observations: &fakeObservations{}})
	uuid, _ := newTestNode(t, h.store)
	ended := clock.Now()
	old := ctrlSessionWithID(t, h, uuid, "old")
	h.register(old)
	old.End(retireSessionClosed)
	h.deregister(old) // touchQ is not running: the end stays queued
	if !queuedTouch(h, uuid) {
		t.Fatal("the end was not queued as the node's last-seen time")
	}
	clock.advance(5 * time.Second)
	next := ctrlSessionWithID(t, h, uuid, "next")
	h.register(next)
	t.Cleanup(func() { h.deregister(next); next.End(endRevoked) })
	if queuedTouch(h, uuid) {
		t.Fatal("the registration left the old end queued; a late write would pull last_seen_at back to it")
	}
	if n, err := h.store.NodeByUUID(uuid); err != nil || n.LastSeenAt == nil || !n.LastSeenAt.After(ended) {
		t.Fatalf("last seen %v after the registration, want after the end %v (%v)", n.LastSeenAt, ended, err)
	}
}

func queuedTouch(h *Hub, uuid string) bool {
	h.touchQ.mu.Lock()
	defer h.touchQ.mu.Unlock()
	_, ok := h.touchQ.pending[uuid]
	return ok
}
