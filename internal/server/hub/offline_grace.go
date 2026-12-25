package hub

import (
	"context"
	"sync"
	"time"
)

// The offline write of a session that leaves the table goes through one
// pending record per node (ADR 0110 decisions 3.5 and 12). A re-registration
// of the node takes the record: one not yet being written is canceled, and
// one being written is waited for, so the online write always lands after
// the offline write on this member.
//
// The record's deadline is the end, except on a cluster member that serves
// the member route, for a direct session (not over the member route, not
// server_dial) that ended because its connection ended: the leader cannot
// tell the agent dying from the agent moving to another member, and the
// agent registers again through the entry within the reconnect grace. Such a
// record is written by the expiry scan, in batches, once an observation
// started after its deadline sees this member leading. One that sees another
// member leading drops it, and the stale sweep has the node; while no
// observation answers, it waits.

// reconnectGraceBase is the part of the reconnect grace that waits on the
// agent's own reconnect schedule and its re-registration, before the storage
// tier stretches it (ADR 0110 decision 12.2): a first redial within 1 s, the
// recent-loss retries after 1, 2 and 4 s, and the registration's write.
const reconnectGraceBase = 10 * time.Second

// offlineGraceScanInterval is how often due records are looked at.
const offlineGraceScanInterval = time.Second

// ReconnectGrace is the reconnect grace for a storage tier's stretch: the
// gap between the two ends' keepalives judging a cut connection dead, which
// the tier does not change, plus the stretched reconnect and registration.
func ReconnectGrace(stretch func(time.Duration) time.Duration) time.Duration {
	return laneKeepAliveInterval + stretch(reconnectGraceBase)
}

// LeaderObservations is this member's view of who leads, as the expiry scan
// reads it: Started numbers each observation attempt as it starts, failed
// ones included; Latest is the newest successful observation's number and
// whether it named this member.
type LeaderObservations interface {
	Started() uint64
	Latest() (seq uint64, self bool)
}

// LocalLeadership is the pure in-memory view of this member's own database
// node's leadership, as the hub's pending offline writes read it (ADR 0110
// decision 12.6, GWKS-1012):
//   - known: whether the local node has reported its leadership state yet.
//   - leading: whether the local node currently believes it leads.
//   - lossSeq: monotonically incremented whenever the local node stops
//     leading (even if leadership later returns before the next scan).
type LocalLeadership func() (known, leading bool, lossSeq uint64)

// ReconnectGraceConfig turns the grace on, for the hub of a cluster member
// that serves the member route (whose server runs the leader observation).
type ReconnectGraceConfig struct {
	// Grace defers the offline write of a direct session's connection end.
	Grace time.Duration
	// Observations is the member's leader observation. A due record waits
	// for one started after its deadline as long as none answers: no answer
	// says nothing about who leads (ADR 0110 decision 12.6, GWKS-981).
	Observations LeaderObservations
	// LocalLeadership, when set, reads this member's own database node's
	// leadership purely from memory (no I/O). A pending offline record is
	// dropped once the local database node loses leadership, even if
	// leadership later returns to this member while Observations are still
	// failing (ADR 0110 decision 12.6, GWKS-1012).
	LocalLeadership LocalLeadership
}

// SetReconnectGrace turns the reconnect grace on. Call before the first
// agent connects; a single server and a member that does not serve the
// member route never call it, and every record they place is written at
// once.
func (h *Hub) SetReconnectGrace(cfg ReconnectGraceConfig) {
	h.offline.mu.Lock()
	defer h.offline.mu.Unlock()
	h.offline.cfg = cfg
}

// DefersOfflineWrites reports whether the reconnect grace is on: a server
// that never called SetReconnectGrace writes a node offline at its session's
// end.
func (h *Hub) DefersOfflineWrites() bool {
	h.offline.mu.Lock()
	defer h.offline.mu.Unlock()
	return h.offline.cfg.Observations != nil || h.offline.cfg.Grace > 0
}

func (g *offlineGrace) graceWindow() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cfg.Grace
}

func (g *offlineGrace) isPending(uuid string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.pending[uuid]
	return p != nil && !p.writing
}

// pendingOffline is one node's offline write that has not landed yet.
type pendingOffline struct {
	owner    *Session
	endedAt  time.Time
	deadline time.Time
	grace    time.Duration
	// lossSeq is the local database node's leadership-loss counter read when
	// the record was placed. If it advances, this member lost leadership in
	// between and the node belongs to the new leader (GWKS-1012).
	lossSeq uint64
	// observing: the deadline passed and observedBefore holds the attempt
	// number seen then; only a later successful observation counts.
	observing      bool
	observedBefore uint64
	// fenced: the owner fenced its reports (Session.fenceReports), so a
	// report it validated cannot land after the offline write.
	fenced bool
	// writing: claimed, the write is in flight; done closes when it lands.
	writing bool
	done    chan struct{}
}

// offlineGrace holds the pending offline writes, at most one per node. Lock
// order: Hub.mu, then mu; no I/O under either.
type offlineGrace struct {
	mu      sync.Mutex
	cfg     ReconnectGraceConfig
	pending map[string]*pendingOffline
	// write, set only by tests, stands in for the store's offline write
	// (writeOffline).
	write func(lastSeen map[string]time.Time) ([]string, error)
}

// writeOffline writes nodes offline with their sessions' ends as last-seen
// times, one transaction: the expiry scan's batches and a single server's
// owner write alike.
func (h *Hub) writeOffline(lastSeen map[string]time.Time) ([]string, error) {
	if h.offline.write != nil {
		return h.offline.write(lastSeen)
	}
	return h.store.SetNodesOfflineAt(lastSeen)
}

// graceFor is how long the offline write of s, ended for reason, waits.
func (g *offlineGrace) graceFor(s *Session, reason string) time.Duration {
	// keepsNode ends write nothing and place no record; this is only asked
	// for the rest.
	if s.path.memberRoute || s.path.serverDial {
		return 0
	}
	if reason != retireSessionClosed && reason != endCtrlWriteFailed {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cfg.Grace
}

// placeLocked records s's offline write, due grace after the end. On a
// single server (no leader observation) the owner claims it at once: it
// writes it once its reports are fenced and calls finish. In a cluster the
// expiry scan writes it. Called under Hub.mu, while s leaves the table, so a
// registration cannot fall between the two.
func (g *offlineGrace) placeLocked(s *Session, endedAt time.Time, grace time.Duration) *pendingOffline {
	return g.placeWithDeadlineLocked(s, endedAt, endedAt.Add(grace), grace)
}

func (g *offlineGrace) placeWithDeadlineLocked(s *Session, endedAt, deadline time.Time, grace time.Duration) *pendingOffline {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending == nil {
		g.pending = map[string]*pendingOffline{}
	}
	var lossSeq uint64
	if g.cfg.LocalLeadership != nil {
		_, _, lossSeq = g.cfg.LocalLeadership()
	}
	rec := &pendingOffline{owner: s, endedAt: endedAt, deadline: deadline, grace: grace, lossSeq: lossSeq, writing: grace <= 0 && g.cfg.Observations == nil, done: make(chan struct{})}
	// A record already there is an earlier end of the node: a newer end
	// replaces it (one whose write is in flight finishes on its own).
	g.pending[s.NodeUUID] = rec
	return rec
}

// markFenced lets the expiry scan claim rec, whose owner's reports are
// fenced, and runs then (memory only) in the same hold: a registration that
// takes the record afterwards sees what then did. False, without running
// then, when a registration already canceled it.
func (g *offlineGrace) markFenced(uuid string, rec *pendingOffline, then func()) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending[uuid] != rec {
		return false
	}
	rec.fenced = true
	then()
	return true
}

// takeLocked removes the node's record for a registration: had reports
// there was one, and inFlight is the done of a write in flight. Called under
// Hub.mu.
func (g *offlineGrace) takeLocked(uuid string) (inFlight <-chan struct{}, had bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rec := g.pending[uuid]
	if rec == nil {
		return nil, false
	}
	if rec.writing {
		return rec.done, true
	}
	delete(g.pending, uuid)
	return nil, true
}

// finish ends rec's write: it leaves the table if it is still there, and
// whoever waits on it goes on.
func (g *offlineGrace) finish(uuid string, rec *pendingOffline) {
	g.mu.Lock()
	if g.pending[uuid] == rec {
		delete(g.pending, uuid)
	}
	g.mu.Unlock()
	close(rec.done)
}

// ForgetAll drops every record whose write is not in flight: the business
// generation stops, and its nodes belong to the next process or the new
// leader. Memory only.
func (g *offlineGrace) ForgetAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for uuid, rec := range g.pending {
		if !rec.writing {
			delete(g.pending, uuid)
		}
	}
}

// claimDue claims up to limit records that are due and may be written now,
// and drops those whose local database node lost leadership or where an
// observation shows another member to lead. held reports whether the table
// has a session for a node. Called under Hub.mu (read).
func (g *offlineGrace) claimDue(now time.Time, limit int, held func(uuid string) bool) (claimed map[string]*pendingOffline, dropped []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	obs := g.cfg.Observations
	var localKnown, localLeading bool
	var localLossSeq uint64
	if g.cfg.LocalLeadership != nil {
		localKnown, localLeading, localLossSeq = g.cfg.LocalLeadership()
	}
	for uuid, rec := range g.pending {
		if rec.writing {
			continue
		}
		if g.cfg.LocalLeadership != nil && localLossSeq != rec.lossSeq {
			delete(g.pending, uuid)
			dropped = append(dropped, uuid)
			continue
		}
		if len(claimed) >= limit {
			if g.cfg.LocalLeadership == nil {
				break
			}
			continue
		}
		if !rec.fenced || now.Before(rec.deadline) {
			continue
		}
		if held(uuid) {
			delete(g.pending, uuid)
			continue
		}
		if g.cfg.LocalLeadership != nil && localKnown && !localLeading {
			delete(g.pending, uuid)
			dropped = append(dropped, uuid)
			continue
		}
		if obs != nil {
			if !rec.observing {
				rec.observing, rec.observedBefore = true, obs.Started()
				continue
			}
			// No answer since the deadline: keep waiting. The record ends
			// with an answer, a registration, a local database leadership
			// loss, or ForgetAll when the generation stops; the stale sweep
			// stays the backstop.
			seq, self := obs.Latest()
			if seq <= rec.observedBefore {
				continue
			}
			if !self {
				delete(g.pending, uuid)
				dropped = append(dropped, uuid)
				continue
			}
		}
		rec.writing = true
		if claimed == nil {
			claimed = map[string]*pendingOffline{}
		}
		claimed[uuid] = rec
	}
	return claimed, dropped
}

// runOfflineGrace writes due records until ctx ends (RunNodeQueues).
func (h *Hub) runOfflineGrace(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h.writeDueOffline()
	}
}

// writeDueOffline writes the due records, one transaction per batch of at
// most nodeQueueBatchMax: a registration waiting on one of them waits for
// one batch at most.
func (h *Hub) writeDueOffline() {
	for {
		if h.writeDueOfflineBatch() < nodeQueueBatchMax {
			return
		}
	}
}

func (h *Hub) writeDueOfflineBatch() int {
	h.mu.RLock()
	claimed, dropped := h.offline.claimDue(h.now(), nodeQueueBatchMax, func(uuid string) bool { return h.sessions[uuid] != nil })
	h.mu.RUnlock()
	if len(dropped) > 0 {
		h.log.Info("offline write dropped: this member no longer leads", "nodes", dropped)
	}
	if len(claimed) == 0 {
		return 0
	}
	at := make(map[string]time.Time, len(claimed))
	for uuid, rec := range claimed {
		at[uuid] = rec.endedAt
	}
	written, err := h.writeOffline(at)
	writtenSet := make(map[string]struct{}, len(written))
	for _, uuid := range written {
		writtenSet[uuid] = struct{}{}
	}
	for uuid, rec := range claimed {
		if err == nil {
			if _, ok := writtenSet[uuid]; ok {
				h.log.Info("node written offline after the reconnect grace", "node", uuid, "ended_at", rec.endedAt, "grace", rec.grace)
			} else {
				h.log.Info("offline write skipped: node has newer last_seen_at", "node", uuid, "ended_at", rec.endedAt)
			}
		}
		h.offline.finish(uuid, rec)
	}
	if err != nil {
		h.log.Warn("offline write after the reconnect grace failed; the stale sweep writes the nodes that do not come back", "nodes", len(claimed), "err", err)
	}
	return len(claimed)
}

// settleOffline goes on with s's record once s left the table and fenced its
// reports. On a single server the owner writes it now; in a cluster the end
// becomes the node's last-seen time (the heartbeat queue), so failover and
// Reconnecting count from it as they do from an offline write, and the
// expiry scan may claim the record from here on.
func (h *Hub) settleOffline(s *Session, rec *pendingOffline) {
	if rec == nil {
		return
	}
	if rec.writing {
		_, _ = h.writeOffline(map[string]time.Time{s.NodeUUID: rec.endedAt})
		h.offline.finish(s.NodeUUID, rec)
		return
	}
	// Queued in the same hold that lets the scan claim it: a registration
	// that cancels the record afterwards forgets the queued end (register),
	// one before it leaves nothing to queue.
	h.offline.markFenced(s.NodeUUID, rec, func() { h.touchQ.submit(s.NodeUUID, rec.endedAt.UTC()) })
}
