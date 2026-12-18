package agentupgrade

import (
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// DefaultSlots is how many upgrades hold a slot at once across the platform
// (ADR 0090 decision 1). It is a server constant: Config.Slots exists only
// for tests. Single-node upgrades and batches share the slots.
const DefaultSlots = 8

// Why a queued node of a running batch is not dispatched yet (Wait.Code),
// in their order of precedence (ADR 0090 decision 8).
const (
	// WaitOwnAttempt: the node's earlier upgrade, of the batch Wait names,
	// still holds a slot.
	WaitOwnAttempt = "own_attempt_held"
	// WaitFirstNode: the batch has no node on the target yet, so it upgrades
	// one node at a time; Wait names the one in flight, or nothing when the
	// batch's candidate is itself held back.
	WaitFirstNode = "first_node_pending"
	// WaitConflictsWith: a slot holder that serves a deployment with this
	// node, the earliest started when there are several (Wait names it).
	WaitConflictsWith = "conflicts_with"
	// WaitSlotsFull: every slot is held.
	WaitSlotsFull = "slots_full"
)

// Wait is why a queued node is not dispatched yet. RunID, NodeUUID and Name
// are the upgrade it waits for, when the code names one.
type Wait struct {
	Code     string
	RunID    uint
	NodeUUID string
	Name     string
}

// sharingMaxAge is how long a read of where deployments sit is reused, by
// its age alone (ADR 0090 decision 5).
const sharingMaxAge = 5 * time.Second

// sharing is where deployments sit on the nodes it was read for.
type sharing struct {
	asked    map[string]bool
	byNode   map[string]map[uint]bool
	byDeploy map[uint][]string
	readAt   time.Time
}

// shares reports whether nodes a and b serve a deployment together.
func (sh *sharing) shares(a, b string) bool {
	da, db := sh.byNode[a], sh.byNode[b]
	if len(db) < len(da) {
		da, db = db, da
	}
	for d := range da {
		if db[d] {
			return true
		}
	}
	return false
}

// conflicts are the nodes, among those read, that serve a deployment with
// node.
func (sh *sharing) conflicts(node string) []string {
	seen := map[string]bool{node: true}
	var out []string
	for d := range sh.byNode[node] {
		for _, other := range sh.byDeploy[d] {
			if !seen[other] {
				seen[other] = true
				out = append(out, other)
			}
		}
	}
	return out
}

// sharingCache is the dispatch's last read of where deployments sit, which
// the views reuse, and the deployments whose stored list was reported as
// unreadable. Run discards the read when it exits; the reports are once per
// deployment per process.
type sharingCache struct {
	mu     sync.Mutex
	last   *sharing
	warned map[uint]bool
}

// discard drops the last read.
func (c *sharingCache) discard() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = nil
}

// recent is the last read while it is younger than sharingMaxAge, nil
// otherwise: what a view may judge conflicts by without reading.
func (s *Service) recentSharing() *sharing {
	c := &s.sharing
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		return nil
	}
	if age := s.now().Sub(c.last.readAt); age < 0 || age >= sharingMaxAge {
		return nil
	}
	return c.last
}

// sharingOf is where deployments sit on the nodes, read once for all of them
// (store.DeploymentsOnNodes) unless the last read covers them and is younger
// than sharingMaxAge. The read is done without the cache's lock, so a view
// asking recentSharing meanwhile is not held up by it; only the dispatch pass
// reads.
func (s *Service) sharingOf(nodes []string) (*sharing, error) {
	now := s.now()
	c := &s.sharing
	c.mu.Lock()
	last := c.last
	c.mu.Unlock()
	if last != nil {
		age := now.Sub(last.readAt)
		covered := true
		for _, n := range nodes {
			if !last.asked[n] {
				covered = false
				break
			}
		}
		if covered && age >= 0 && age < sharingMaxAge {
			return last, nil
		}
	}
	rows, unreadable, err := s.st.DeploymentsOnNodes(nodes)
	if err != nil {
		return nil, err
	}
	sh := &sharing{asked: make(map[string]bool, len(nodes)), byNode: map[string]map[uint]bool{}, byDeploy: map[uint][]string{}, readAt: now}
	for _, n := range nodes {
		sh.asked[n] = true
	}
	for _, r := range rows {
		if sh.byNode[r.NodeUUID] == nil {
			sh.byNode[r.NodeUUID] = map[uint]bool{}
		}
		sh.byNode[r.NodeUUID][r.DeploymentID] = true
		sh.byDeploy[r.DeploymentID] = append(sh.byDeploy[r.DeploymentID], r.NodeUUID)
	}
	var report []uint
	c.mu.Lock()
	for _, id := range unreadable {
		if !c.warned[id] {
			if c.warned == nil {
				c.warned = map[uint]bool{}
			}
			c.warned[id] = true
			report = append(report, id)
		}
	}
	c.last = sh
	c.mu.Unlock()
	for _, id := range report {
		s.cfg.Logger.Warn("agent upgrade: a deployment's stored node list does not decode; its nodes are not kept apart", "deployment", id)
	}
	return sh, nil
}

// scheduler hands out the slots of one pass (ADR 0090 decisions 1–3, 9): the
// queue in its order, each node taking a free slot unless it is held back —
// its own earlier upgrade holds a slot, its batch is still on a first node in
// flight, a node it serves a deployment with holds a slot, or every slot is
// held — in which case the next node is looked at.
type scheduler struct {
	limit  int
	held   []store.AgentUpgradeItem // slot holders, and those taken this pass
	share  *sharing                 // nil: no conflicts are known
	opened map[uint]bool            // batches with a node on the target
}

func (sc *scheduler) full() bool { return len(sc.held) >= sc.limit }

// runLimit is the batch's own limit, passed with the claim: N once it has a
// node on the target, 1 before.
func (sc *scheduler) runLimit(run uint) int {
	if sc.opened[run] {
		return sc.limit
	}
	return 1
}

// firstInFlight is the batch's earliest upgrade in flight (an unknown
// outcome is not), nil when it has none.
func (sc *scheduler) firstInFlight(run uint) *store.AgentUpgradeItem {
	var first *store.AgentUpgradeItem
	for index, h := range sc.held {
		if h.RunID == run && h.InFlight() && (first == nil || startedBefore(h, *first)) {
			first = &sc.held[index]
		}
	}
	return first
}

func startedBefore(a, b store.AgentUpgradeItem) bool {
	switch {
	case a.StartedAt == nil || b.StartedAt == nil:
		return a.ID < b.ID
	case a.StartedAt.Equal(*b.StartedAt):
		return a.ID < b.ID
	}
	return a.StartedAt.Before(*b.StartedAt)
}

// wait is why the node cannot take a slot now, nil when it can. Precedence:
// own upgrade, first node, conflict, full slots (decision 8).
func (sc *scheduler) wait(i store.AgentUpgradeItem) *Wait {
	for _, h := range sc.held {
		if h.NodeUUID == i.NodeUUID {
			return &Wait{Code: WaitOwnAttempt, RunID: h.RunID, NodeUUID: h.NodeUUID, Name: h.Name}
		}
	}
	if !sc.opened[i.RunID] {
		if first := sc.firstInFlight(i.RunID); first != nil {
			return &Wait{Code: WaitFirstNode, RunID: first.RunID, NodeUUID: first.NodeUUID, Name: first.Name}
		}
	}
	if sc.share != nil {
		var conflict *store.AgentUpgradeItem
		for index, h := range sc.held {
			if sc.share.shares(i.NodeUUID, h.NodeUUID) && (conflict == nil || startedBefore(h, *conflict)) {
				conflict = &sc.held[index]
			}
		}
		if conflict != nil {
			return &Wait{Code: WaitConflictsWith, RunID: conflict.RunID, NodeUUID: conflict.NodeUUID, Name: conflict.Name}
		}
	}
	if sc.full() {
		return &Wait{Code: WaitSlotsFull}
	}
	return nil
}

// take gives the node a slot for the rest of the pass, as in flight: later
// nodes of its batch see it as the batch's first node.
func (sc *scheduler) take(i store.AgentUpgradeItem, now time.Time) {
	i.StartedAt, i.Phase = &now, "draining"
	sc.held = append(sc.held, i)
}

// untake gives back the slot of a node that did not start after all.
func (sc *scheduler) untake(i store.AgentUpgradeItem) {
	for index, h := range sc.held {
		if h.ID == i.ID {
			sc.held = append(sc.held[:index], sc.held[index+1:]...)
			return
		}
	}
}

// claim is the store's rule for the node's claim: the same limits, and the
// nodes it must not hold a slot beside.
func (s *Service) claim(sc *scheduler, i store.AgentUpgradeItem) store.AgentUpgradeSlots {
	var conflicts []string
	if sc.share != nil {
		conflicts = sc.share.conflicts(i.NodeUUID)
	}
	return store.AgentUpgradeSlots{Limit: sc.limit, RunLimit: sc.runLimit(i.RunID), HeldSince: s.heldSince(), Conflicts: conflicts}
}

func liveRun(r store.AgentUpgradeRun) bool {
	return r.PauseReason == "" && r.InterruptedReason == "" && r.StopRequestedAt == nil
}

// dispatchable is the queued nodes of running batches, in the queue's order.
func dispatchable(items []store.AgentUpgradeItem, runs []store.AgentUpgradeRun) []store.AgentUpgradeItem {
	live := map[uint]bool{}
	for _, r := range runs {
		live[r.ID] = liveRun(r)
	}
	var out []store.AgentUpgradeItem
	for _, i := range items {
		if i.Phase == "queued" && live[i.RunID] {
			out = append(out, i)
		}
	}
	return out
}

// holders are the pending items that hold a slot, in their order.
func (s *Service) holders(items []store.AgentUpgradeItem) []store.AgentUpgradeItem {
	held := s.heldSince()
	var out []store.AgentUpgradeItem
	for _, i := range items {
		if i.HoldsSlot(held) {
			out = append(out, i)
		}
	}
	return out
}

// newScheduler is a scheduler over the holders, for the queue's batches.
// share is where deployments sit, nil when not known.
func (s *Service) newScheduler(holders, queue []store.AgentUpgradeItem, share *sharing) (*scheduler, error) {
	return s.newSchedulerOn(s.st, holders, queue, share)
}

func (s *Service) newSchedulerOn(st *store.Store, holders, queue []store.AgentUpgradeItem, share *sharing) (*scheduler, error) {
	var runIDs []uint
	seen := map[uint]bool{}
	for _, i := range queue {
		if !seen[i.RunID] {
			seen[i.RunID] = true
			runIDs = append(runIDs, i.RunID)
		}
	}
	opened, err := st.AgentUpgradeRunsWithSuccess(runIDs)
	if err != nil {
		return nil, err
	}
	return &scheduler{limit: s.cfg.Slots, held: append([]store.AgentUpgradeItem(nil), holders...), share: share, opened: opened}, nil
}

// waits is why each queued node of a running batch waits, judged as the next
// pass would hand out the slots, by item id; a node the pass would start has
// none. Conflicts are judged by the dispatch's last read (recentSharing):
// the view never reads where deployments sit, and gives no conflicts_with
// without that read. It approximates the pass: the pass skips a node that
// went offline or changed and gives its slot to the next one, which this
// does not foresee.
func (s *Service) waits(items []store.AgentUpgradeItem, runs []store.AgentUpgradeRun) (map[uint]*Wait, error) {
	queue := dispatchable(items, runs)
	if len(queue) == 0 {
		return nil, nil
	}
	sc, err := s.newSchedulerOn(s.apiSt, s.holders(items), queue, s.recentSharing())
	if err != nil {
		return nil, err
	}
	now := s.now()
	var waiting []store.AgentUpgradeItem
	for _, i := range queue {
		if sc.wait(i) != nil {
			waiting = append(waiting, i)
			continue
		}
		sc.take(i, now)
	}
	// Judged against the pass's outcome: a node that was looked at before
	// a later node of its batch became its first node waits for that one.
	candidates := map[uint]bool{}
	out := make(map[uint]*Wait, len(waiting))
	for _, i := range waiting {
		w := sc.wait(i)
		if w != nil && !sc.opened[i.RunID] && w.Code != WaitOwnAttempt && w.Code != WaitFirstNode {
			// The batch has no first node in flight: its first held node
			// shows its own reason, the others wait for a first node.
			if candidates[i.RunID] {
				w = &Wait{Code: WaitFirstNode}
			}
			candidates[i.RunID] = true
		}
		out[i.ID] = w
	}
	return out, nil
}
