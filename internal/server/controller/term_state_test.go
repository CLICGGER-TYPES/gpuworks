package controller

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/placewait"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A member that loses and regains leadership within one business generation
// runs the same Controller again. The new term starts from the store, as a
// member that never led would: nothing an earlier term kept in memory
// survives (G30). The term is entered with a context that is already done, so
// Run returns right after it began the term and nothing of the new term's own
// work can fill the memories again before they are read.
func TestRegainedLeadershipStartsTheControllerWithFreshMemory(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("term-node", store.HashToken("token"), "term-node")
	if err != nil {
		t.Fatal(err)
	}
	c := New(st, nil, nil)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	dep, err := createDeployment(st, &store.Deployment{Name: "earlier-term", NodeID: node.ID, State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	id := dep.ID
	// What the earlier term learned, each written the way the controller
	// writes it.
	c.pool.refuse(id, node.ID, now)
	c.pool.wait(id, now)
	c.pool.notePlaced(id, now)
	c.waits.Wait(id, placewait.Cards{NodeID: node.ID, GPUIndexes: []int{0}}, []string{"holder"}, now)
	c.placements.set(&store.Deployment{ID: id, UpdatedAt: now}, []uint{node.ID})
	c.recordSleepPushed(id, proto.InstanceDesiredState{UUID: "inst"})
	c.drainedUnits(id, []store.Instance{{UUID: "inst"}})
	c.dgpuPushes.mark(id)
	c.imageWaits.set(id, waitedImage)
	c.restoreFailovers(dep, &unitDeployment{}, nil)
	c.failover.set(id, []failoverMove{{Unit: 1, From: "a", To: "b", MovedAt: now}})
	c.failover.setSurges(id, []drainSurge{{}})
	c.recordNoCandidate(dep, map[string]bool{"lost-node": true}, &unitDeployment{}, planning.UnitSuggestFacts{})
	c.autoRepickFailed(id)
	c.orders.HintPlacement(id, []string{"node-a"})
	c.orders.Sightings().Sighted(id, "inst", now)
	ref := store.FileRef{ModelID: 1, NodeID: node.ID}
	c.evictions.Set(ref, "evicting", now)
	c.routes.mu.Lock()
	c.routes.all, c.routes.nodes = true, map[string]struct{}{"term-node": {}}
	c.routes.mu.Unlock()
	c.peerCool.mu.Lock()
	c.peerCool.until = map[[2]uint]time.Time{{1, 2}: now.Add(time.Hour)}
	c.peerCool.mu.Unlock()
	c.syncs.mu.Lock()
	c.syncs.put("sync", &modelSyncRun{cancel: func() {}})
	c.syncs.mu.Unlock()
	c.nodeStatusDirty.Store(true)
	for what, held := range memoryOf(c, id) {
		if !held {
			t.Fatalf("the earlier term's %s was not set up", what)
		}
	}
	generation := c.Placements().Generation()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Run(ctx) // the regained term

	for what, held := range memoryOf(c, id) {
		if held {
			t.Errorf("the regained term still holds the earlier term's %s", what)
		}
	}
	if c.evictions.Get(ref, now) != "" {
		t.Error("the regained term still shows the earlier term's eviction phase")
	}
	if c.Placements().Generation() == generation {
		t.Error("the placements were dropped without moving their generation")
	}
	c.routes.mu.Lock()
	routed := c.routes.all || len(c.routes.nodes) > 0
	c.routes.mu.Unlock()
	c.peerCool.mu.Lock()
	cooling := len(c.peerCool.until) > 0
	c.peerCool.mu.Unlock()
	c.syncs.mu.Lock()
	syncing := len(c.syncs.byKey) > 0
	c.syncs.mu.Unlock()
	if routed || cooling || syncing || c.nodeStatusDirty.Load() {
		t.Errorf("routes=%v cooldowns=%v syncs=%v dirty=%v after the term began", routed, cooling, syncing, c.nodeStatusDirty.Load())
	}
	// Configuration is not memory of a term.
	if c.Orders() == nil || c.PlacementWaits() == nil || c.retryBackoff == 0 {
		t.Fatal("beginning a term dropped the controller's wiring")
	}
}

// A term begins without the wake sightings an earlier term kept. They are
// checked at the term's first look at the clock, after it began and before
// it ends, so the reset as the term ends cannot stand in for this one.
func TestATermBeginsWithoutTheWakeSightingsAnEarlierTermKept(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := New(st, nil, nil)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	c.orders.Sightings().Ordered(7, "inst", now.Add(-2*time.Hour))
	if !c.orders.Sightings().Holds(7) {
		t.Fatal("fixture: the earlier term's sighting was not kept")
	}
	var looked, heldAtStart atomic.Bool
	c.now = func() time.Time {
		if looked.CompareAndSwap(false, true) {
			heldAtStart.Store(c.orders.Sightings().Holds(7))
		}
		return now
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Run(ctx)
	if !looked.Load() {
		t.Fatal("the term never looked at the clock, so nothing was checked while it ran")
	}
	if heldAtStart.Load() {
		t.Error("the term began holding the wake sightings an earlier term kept")
	}
}

// A term drops the wake sightings it kept when it ends, not only when the
// next term begins: a member that leads again may serve a sleep from its API
// before its next term has begun (GWKS-1097), and must not count a wake from
// what it saw before it stepped down. Every look at the clock, after the term
// began, stands for its own work: it sights a wake.
func TestATermEndsWithoutTheWakeSightingsItKept(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := New(st, nil, nil)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var sighted atomic.Bool
	c.now = func() time.Time {
		sighted.Store(true)
		c.orders.Sightings().Ordered(7, "inst", now.Add(-2*time.Hour))
		return now
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Run(ctx)
	if !sighted.Load() {
		t.Fatal("the term never looked at the clock, so it sighted nothing to drop")
	}
	if c.orders.Sightings().Holds(7) {
		t.Error("the ended term left its wake sightings for whatever reads them before the next term begins")
	}
}

// Every Controller field is either memory of a leadership term, dropped by
// beginTerm (termMemories), or said here to outlive a term.
func TestEveryControllerFieldIsTermClassified(t *testing.T) {
	term := map[string]bool{
		"pool": true, "placements": true, "sleepPushes": true, "drainClocks": true, "dgpuPushes": true,
		"imageWaits": true, "failover": true, "downloadUsers": true, "syncs": true, "routes": true,
		"observation": true, "peerCool": true, "evictions": true, "waits": true,
		"orders":          true, // its placement hints and wake sightings
		"nodeStatusDirty": true,
		"imageRefsNotify": true,
	}
	outlives := map[string]string{
		"cacheCopies":   "reseeded from the store by every Run (primeCacheCopyClaims)",
		"watchingSince": "set by every Run",
		"q":             "replaced by every Run once the earlier one closed it",
		"cacheQ":        "replaced by every Run once the earlier one closed it",
		"enginePorts":   "configuration",
		"retryBackoff":  "configuration",
		"offlineGrace":  "configuration",
		"maxAttempts":   "configuration",
		"startTimeout":  "configuration",
		"store":         "a dependency",
		"networks":      "a dependency",
		"hub":           "a dependency",
		"log":           "a dependency",
		"servingDial":   "a dependency",
		"views":         "dependencies",
		"gates":         "a dependency",
		"now":           "the clock",
	}
	ty := reflect.TypeOf(Controller{})
	seen := map[string]bool{}
	for i := 0; i < ty.NumField(); i++ {
		name := ty.Field(i).Name
		seen[name] = true
		if !term[name] && outlives[name] == "" {
			t.Errorf("Controller.%s is not classified: if a term learns it, reset it in termMemories; otherwise say here why it outlives a term", name)
		}
	}
	for name := range term {
		if !seen[name] {
			t.Errorf("term lists %s, which Controller no longer has", name)
		}
	}
	for name := range outlives {
		if !seen[name] {
			t.Errorf("outlives lists %s, which Controller no longer has", name)
		}
	}
	if n := len((&Controller{}).termMemories()); n != len(term) {
		t.Fatalf("termMemories resets %d memories; %d fields are classified as term memory", n, len(term))
	}
}
