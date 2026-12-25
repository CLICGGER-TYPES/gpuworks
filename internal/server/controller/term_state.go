package controller

import "time"

// A Controller is built once per business generation but runs once per
// leadership term: a cluster member that loses and regains leadership within
// one generation calls Run again on the same Controller. What a term keeps in
// memory was true of the cluster as that term saw it; another member may have
// led in between, and every member that takes over starts empty. So Run
// begins each term by dropping it (beginTerm), and the term rebuilds what it
// needs from the store, as a new controller would.
//
// termMemories is every such memory. TestEveryControllerFieldIsTermClassified
// fails until a new Controller field is either listed here or said to outlive
// a term.
func (c *Controller) termMemories() []func() {
	return []func(){
		c.pool.reset,
		c.placements.reset,
		c.sleepPushes.reset,
		c.drainClocks.reset,
		c.dgpuPushes.reset,
		c.imageWaits.reset,
		c.failover.reset,
		c.downloadUsers.reset,
		c.syncs.reset,
		c.routes.reset,
		c.observation.reset,
		c.peerCool.reset,
		c.evictions.Reset,
		c.waits.Reset,
		// The operator's queued nodes for the next replicas, and where a
		// sleep's guard counts each wake in flight from; the order lock
		// itself is not memory of a term.
		func() {
			c.orders.ForgetPlacementHints()
			c.orders.Sightings().Reset()
		},
		func() { c.nodeStatusDirty.Store(false) },
		func() {
			select {
			case <-c.imageRefsNotify:
			default:
			}
		},
	}
}

// beginTerm drops what an earlier term of this controller kept in memory.
// The earlier Run has returned: only the API's readers of the shared memories
// (placements, evictions, waits, orders) may still look, each under its own
// lock.
func (c *Controller) beginTerm() {
	for _, reset := range c.termMemories() {
		reset()
	}
}

func (m *poolMemory) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refused, m.waiting, m.placed = map[uint]map[uint]time.Time{}, map[uint]time.Time{}, map[uint]time.Time{}
}

// reset moves the generation, so a reader that cached the placements by it
// reads them again.
func (p *preparationPlacements) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.nodes) > 0 {
		p.generation++
	}
	p.nodes = map[uint]preparationPlacement{}
}

func (p *sleepPushes) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byDep = map[uint]map[string]sleepOrder{}
}

func (d *drainClocks) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byDep = map[uint]map[string]time.Time{}
}

// reset drops the pushes still pending: the agents of a new term connect to
// its leader and are handed their full desired state then.
func (p *dgpuLimitPushes) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = map[uint]bool{}
}

func (w *imageWaits) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.byDep = map[uint]uint{}
}

// reset drops the moves in flight; restored is dropped with them, so the
// next term reads them back from the events. It leaves leading alone:
// leading is per run, set by lead when a run starts and cleared when it
// ends (node_failover_term.go), while reset is the memory of a term, run at
// the start of a run (beginTerm) and again at its end. This comment is
// leading's classification; TestEveryControllerFieldIsTermClassified sees
// only Controller's own fields, and failover is listed there as term
// memory.
func (f *nodeFailover) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves, f.noneSince, f.drains = map[uint][]failoverMove{}, map[uint]time.Time{}, map[uint][]drainSurge{}
	f.repicked, f.restored = map[uint]time.Time{}, map[uint]bool{}
}

func (c *downloadDependencyCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byModel, c.generation, c.undecodable, c.undecodableErr = nil, 0, nil, nil
}

// reset forgets the syncs an earlier term ran; Run cancelled each when it
// ended.
func (r *modelSyncRuns) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byKey = map[string]*modelSyncRun{}
	r.orphanSince = map[string]time.Time{}
	r.awaited = nil
	r.ended = false
}

func (r *eventRoutes) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.all, r.unsettled = false, false
	r.nodes, r.modelFiles, r.readers = map[string]struct{}{}, map[string]struct{}{}, map[uint]struct{}{}
}

// reset drops the refreshes asked for; Run asks for every template again.
func (o *observationRefresh) reset() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.all, o.templates = false, map[uint]struct{}{}
	select {
	case <-o.signal:
	default:
	}
}

func (p *pairCooldown) reset() {
	p.mu.Lock()
	p.until = map[[2]uint]time.Time{}
	p.mu.Unlock()
	p.relayed.mu.Lock()
	p.relayed.active = map[[2]uint]string{}
	p.relayed.mu.Unlock()
}
