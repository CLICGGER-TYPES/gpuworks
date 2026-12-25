package controller

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Timeline events of node replacement, on the deployment.
const (
	EventNodeReplaced            = store.EventNodeReplaced
	EventNodeReplaceReverted     = store.EventNodeReplaceReverted
	EventNodeReplaceNoCandidate  = "NODE_REPLACE_NO_CANDIDATE"
	nodeReplaceEventKind         = store.EventKindAutomation
	nodeReplacedMessage          = "its node was offline beyond the replacement wait; replaced on another node"
	nodeReplaceCandidateTrials   = 3
	nodeReplaceNoCandidateRepeat = 10 * time.Minute
)

// failoverMove is one rank a lost node made the controller move, kept until
// the unit runs on its new node: if the lost node returns first, the move is
// undone. An undone move is kept, returned, until the unit runs on its node
// again: the unit is then recovered there, which a scheduling hold on the
// node does not stop (unit_recovery.go). It is that recovery only while the
// unit would start as the undoing left it: a stop drops it (forgetStopped),
// and so does an edit of what the unit starts with (returned_launch.go);
// other writes of the deployment's row do not. It lives in memory; a server
// that has just started reads it back from the NODE_REPLACED and
// NODE_REPLACE_REVERTED events (node_failover_restore.go).
type failoverMove struct {
	Role      string
	Unit      int
	Rank      int
	From, To  string // node UUIDs
	MovedAt   time.Time
	unitAfter planning.PDUnit // the unit as the move (or, returned, its undoing) wrote it
	returned  bool
	// undone is, for a returned move, what the unit starts with by the
	// deployment's row as its undoing left it; nil when that could not be
	// read, which no row matches.
	undone *returnedLaunch
}

// nodeFailover is the controller's memory of node replacement.
type nodeFailover struct {
	mu        sync.Mutex
	moves     map[uint][]failoverMove // by deployment
	noneSince map[uint]time.Time      // last NODE_REPLACE_NO_CANDIDATE, by deployment
	drains    map[uint][]drainSurge   // units moving off draining nodes (node_failover_drain.go)
	repicked  map[uint]time.Time      // last automatic re-pick that found no nodes, by deployment (unit_auto.go)
	restored  map[uint]bool           // deployments whose moves were read back from the events (node_failover_restore.go)
	// leading is set while the controller runs (lead, node_failover_term.go).
	leading bool
}

// forgetStopped drops what node replacement keeps about a deployment's
// running units: its drain surges, which are worked out again from its units,
// the times that space out its no-candidate events and re-picks, so a
// deployment started again reports and re-picks at once, and its undone
// moves. An undone move is a recovery only while the deployment runs: a unit
// a stopped deployment starts again is new scheduling, which a hold on its
// node refuses (ADR 0070, decision 8).
func (f *nodeFailover) forgetStopped(dep uint) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.noneSince, dep)
	delete(f.drains, dep)
	delete(f.repicked, dep)
	if moves, ok := f.moves[dep]; ok {
		kept := slices.DeleteFunc(slices.Clone(moves), func(m failoverMove) bool { return m.returned })
		if len(kept) == 0 {
			delete(f.moves, dep)
		} else {
			f.moves[dep] = kept
		}
	}
}

// forgetMoves drops a deployment's moves. Those not undone are kept while it
// is stopped: it starts again where they put its ranks, and reading them back
// from its events (restoreFailovers) only goes so far back and misses a move
// whose event was not written.
func (f *nodeFailover) forgetMoves(dep uint) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.moves, dep)
	delete(f.restored, dep)
}

func (f *nodeFailover) get(dep uint) []failoverMove {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]failoverMove(nil), f.moves[dep]...)
}

// returnedTo are, by rank, the nodes (UUIDs) a unit of the deployment was
// moved back to when they came back and has not run on since, while it would
// start as the undoing left it; nil when none. A stop since, or an edit of
// what the unit starts with, makes its start new scheduling. The unit's own
// ranks and cards were compared by this pass's revertFailovers, which runs
// before any unit starts; dep is compared here again.
func (f *nodeFailover) returnedTo(dep *store.Deployment, role string, unit int) map[int]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out map[int]string
	for _, move := range f.moves[dep.ID] {
		if move.returned && move.Role == role && move.Unit == unit && move.undone.rowAsBefore(dep) {
			if out == nil {
				out = map[int]string{}
			}
			out[move.Rank] = move.From
		}
	}
	return out
}

// returnedRanks are the ranks of every deployment's kept moves, each on the
// node it was moved off (Retries.ReturnedRanks): an undone move's rank goes
// back there, and one not undone yet may, while the unit has not run on its
// new node (revertFailovers undoes it when the node is back first). So the
// node keeps its work from the move until the unit runs on one node or the
// other, also while its own rows are confirmed stopped and dropped on its
// return, before the move is undone. A move is kept only while its unit has
// not run where it was moved, and, undone, would start as the undoing left
// it, as of the deployment's last pass (revertFailovers); returnedTo checks
// the row again at the launch. Nothing is answered while the controller does
// not run: on a cluster member that does not lead scheduling the moves are
// another member's (node_failover_term.go).
func (f *nodeFailover) returnedRanks() []store.ReturnedRank {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.leading {
		return nil
	}
	var out []store.ReturnedRank
	for dep, moves := range f.moves {
		for _, move := range moves {
			out = append(out, store.ReturnedRank{DeploymentID: dep, NodeUUID: move.From})
		}
	}
	return out
}

func (f *nodeFailover) set(dep uint, moves []failoverMove) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.moves == nil {
		f.moves = map[uint][]failoverMove{}
	}
	if len(moves) == 0 {
		delete(f.moves, dep)
		return
	}
	f.moves[dep] = moves
}

// replaceAfter is the deployment's node replacement wait; 0 never replaces.
func replaceAfter(dep *store.Deployment) time.Duration {
	return time.Duration(dep.NodeReplaceAfterSec) * time.Second
}

// failoverPoolReplicas retires the single-node replicas whose node is lost:
// the rows of an offline node are dropped (its agent removes the containers
// when it reconnects) and the candidate pool starts the replicas elsewhere.
// The replicas did not fail, so no retry is spent. A node offline but not yet
// lost brings the deployment back when it would be. A deployment no other
// online node may run (one pinned to its node) keeps its replicas: there is
// nowhere to move them, and they come back with their node.
func (c *Controller) failoverPoolReplicas(deployment *unitDeployment, insts []store.Instance) ([]store.Instance, error) {
	dep := deployment.dep
	after := replaceAfter(dep)
	if after <= 0 || len(deployment.units) == 0 || !deployment.units[0].Pool() {
		return insts, nil
	}
	now := c.now()
	nodes := map[uint]*store.Node{}
	var lost []store.Instance
	for _, inst := range insts {
		if inst.Headless || !planning.InstanceActive(inst.State) || inst.State == proto.InstDraining {
			continue
		}
		node, ok := nodes[inst.NodeID]
		if !ok {
			n, err := c.store.NodeByID(inst.NodeID)
			if err != nil {
				continue
			}
			node, nodes[inst.NodeID] = n, n
		}
		if c.hub.Online(node.UUID) {
			continue
		}
		if seen := c.sighted(node); !planning.NodeLost(seen, false, after, now) {
			if at := planning.LostSince(seen, after); !at.IsZero() {
				c.q.addAfter(depKey(dep.ID), at.Sub(now))
			}
			continue
		}
		lost = append(lost, inst)
	}
	if len(lost) == 0 || !c.anotherNodeMayRun(deployment, lost) {
		return insts, nil
	}
	uuids := make([]string, 0, len(lost))
	events := make([]store.EventRecord, 0, len(lost))
	for _, inst := range lost {
		node := nodes[inst.NodeID]
		uuids = append(uuids, inst.UUID)
		events = append(events, store.EventRecord{
			Kind: nodeReplaceEventKind,
			Code: EventNodeReplaced,
			Params: map[string]any{
				"from": node.DisplayName(), "instances": []string{inst.UUID}, "after_sec": dep.NodeReplaceAfterSec,
				store.EventParamNodeUUIDs: []string{node.UUID},
			},
		})
	}
	if err := c.store.RetireInstancesWithEvents(dep, uuids, nodeReplacedMessage, events); err != nil {
		if !staleTerm(err) {
			c.q.addAfter(depKey(dep.ID), c.retryBackoff)
		}
		return insts, err
	}
	for _, inst := range lost {
		node := nodes[inst.NodeID]
		c.log.Warn("replica's node lost; replacing it on another node", "dep", dep.ID, "instance", inst.UUID, "node", node.UUID)
	}
	c.q.addAfter(depKey(dep.ID), c.retryBackoff)
	if err := c.pushRemoveOnline(insts, uuids); err != nil {
		return insts, err
	}
	out := append([]store.Instance(nil), insts...)
	gone := map[string]bool{}
	for _, inst := range lost {
		gone[inst.UUID] = true
	}
	for i := range out {
		if gone[out[i].UUID] {
			out[i].State = proto.InstRemoving
		}
	}
	return out, nil
}

// anotherNodeMayRun reports whether an online, schedulable node other than
// the lost replicas' own satisfies the deployment's node requirements.
func (c *Controller) anotherNodeMayRun(deployment *unitDeployment, lost []store.Instance) bool {
	gone := map[uint]bool{}
	for _, inst := range lost {
		gone[inst.NodeID] = true
	}
	nodes, err := c.store.FleetNodes()
	if err != nil {
		return false
	}
	for i := range nodes {
		node := &nodes[i]
		if gone[node.ID] || !c.hub.Online(node.UUID) || !node.Scheduling.TakesReplicas() {
			continue
		}
		if c.matchDeploymentRequirements(deployment, node) == nil {
			return true
		}
	}
	return false
}

// failoverNamedUnits moves the ranks of a multi-node or PD deployment off
// lost nodes, and undoes a move whose lost node came back before the unit
// ran on its new one. It reports whether the placement was rewritten, by it
// or by another write meanwhile (placementMoved): the pass then ends, and the
// next one reconciles the new placement.
func (c *Controller) failoverNamedUnits(ctx context.Context, deployment *unitDeployment, match planning.UnitMatch) (bool, error) {
	dep := deployment.dep
	if len(deployment.units) == 0 || deployment.units[0].Pool() {
		return false, nil
	}
	if reverted, err := c.revertFailovers(ctx, dep, deployment, match); reverted || err != nil {
		return reverted, err
	}
	after := replaceAfter(dep)
	if after <= 0 {
		return false, nil
	}
	now := c.now()
	lost := map[string]bool{}
	for uuid, node := range deployment.nodes {
		if c.hub.Online(uuid) {
			continue
		}
		seen := c.sighted(node)
		if planning.NodeLost(seen, false, after, now) {
			lost[uuid] = true
		} else if at := planning.LostSince(seen, after); !at.IsZero() {
			c.q.addAfter(depKey(dep.ID), at.Sub(now))
		}
	}
	if len(lost) == 0 {
		return false, nil
	}
	plan, err := c.planFailover(ctx, deployment, lost)
	if err != nil || plan == nil {
		return false, err
	}
	events := make([]store.EventRecord, 0, len(plan.moves))
	for _, move := range plan.moves {
		params := map[string]any{"from": c.nodeName(deployment, move.From), "to": c.nodeName(deployment, move.To), "after_sec": dep.NodeReplaceAfterSec, "unit": move.Unit + 1, "rank": move.Rank,
			store.EventParamNodeUUIDs: nodeUUIDList(move.From, move.To)}
		if move.Role != "" {
			params["role"] = move.Role
		}
		events = append(events, store.EventRecord{Kind: nodeReplaceEventKind, Code: EventNodeReplaced, Params: params})
	}
	if err := c.writeUnits(ctx, dep, deployment, plan.units, events...); err != nil {
		if c.placementMoved(dep, err) {
			return true, nil
		}
		if !staleTerm(err) {
			c.log.Warn("node replacement could not be written", "dep", dep.ID, "err", err)
			c.q.addAfter(depKey(dep.ID), c.retryBackoff)
		}
		return false, err
	}
	moves := c.failover.get(dep.ID)
	for _, move := range plan.moves {
		move.MovedAt = now
		moves = append(moves, move)
		c.log.Warn("rank's node lost; unit moved to another node", "dep", dep.ID, "role", move.Role, "unit", move.Unit, "rank", move.Rank, "from", move.From, "to", move.To)
	}
	c.failover.set(dep.ID, moves)
	c.q.add(depKey(dep.ID))
	return true, nil
}

// revertFailovers undoes a move whose lost node is back online while the
// moved unit has not run on its new node yet, and forgets a move once the
// unit runs there; an undone move is forgotten once the unit runs on its
// node again, or what it starts with is edited (returnedLaunch). It reports
// whether the placement was rewritten, as failoverNamedUnits does.
func (c *Controller) revertFailovers(ctx context.Context, dep *store.Deployment, deployment *unitDeployment, match planning.UnitMatch) (bool, error) {
	var pd *planning.PDPlacement
	if deployment.pd != nil {
		pd = deployment.pd.placement
	}
	units := placedUnits(dep, deployment, pd)
	if err := c.restoreFailovers(dep, deployment, units); err != nil {
		return false, err
	}
	moves := c.failover.get(dep.ID)
	if len(moves) == 0 {
		return false, nil
	}
	var keep, reverted []failoverMove
	for _, move := range moves {
		list := units[move.Role]
		if move.Unit >= len(list) || !sameUnit(list[move.Unit], move.unitAfter) {
			continue // the unit was edited since: the move is history
		}
		if move.returned && !move.undone.startsAsBefore(dep, list[move.Unit]) {
			continue // what the unit starts with was edited since its undoing: no recovery any more
		}
		if unitRunning(match, move.Role, move.Unit) {
			continue // it runs on its new node (or, returned, on its own): no going back
		}
		if move.returned || !c.hub.Online(move.From) {
			keep = append(keep, move)
			continue
		}
		list[move.Unit] = planning.WithRankOn(list[move.Unit], move.Rank, move.From)
		reverted = append(reverted, move)
	}
	if len(reverted) == 0 {
		c.failover.set(dep.ID, keep)
		return false, nil
	}
	events := make([]store.EventRecord, 0, len(reverted))
	for _, move := range reverted {
		params := map[string]any{"from": c.nodeName(deployment, move.To), "to": c.nodeName(deployment, move.From), "unit": move.Unit + 1, "rank": move.Rank,
			store.EventParamNodeUUIDs: nodeUUIDList(move.To, move.From)}
		if move.Role != "" {
			params["role"] = move.Role
		}
		events = append(events, store.EventRecord{Kind: nodeReplaceEventKind, Code: EventNodeReplaceReverted, Params: params})
	}
	if err := c.writeUnits(ctx, dep, deployment, units, events...); err != nil {
		if c.placementMoved(dep, err) {
			// The next pass undoes the moves whose units are still there.
			c.failover.set(dep.ID, append(keep, reverted...))
			return true, nil
		}
		if !staleTerm(err) {
			c.log.Warn("node replacement could not be undone", "dep", dep.ID, "err", err)
			c.failover.set(dep.ID, append(keep, reverted...))
			c.q.addAfter(depKey(dep.ID), c.retryBackoff)
		}
		return false, err
	}
	written, writtenUnits := c.writtenUnits(dep.ID, deployment)
	for _, move := range reverted {
		returned := move
		returned.returned, returned.unitAfter = true, units[move.Role][move.Unit]
		if list := writtenUnits[move.Role]; move.Unit < len(list) {
			returned.undone = returnedLaunchOf(written, list[move.Unit])
		}
		keep = append(keep, returned)
	}
	c.failover.set(dep.ID, keep)
	c.q.add(depKey(dep.ID))
	return true, nil
}

// placedUnits are, by role, the units of the deployment's row dep; pd is its
// PD placement, nil for an ordinary multi-node deployment.
func placedUnits(dep *store.Deployment, deployment *unitDeployment, pd *planning.PDPlacement) map[string][]planning.PDUnit {
	units := map[string][]planning.PDUnit{}
	if deployment.pd != nil {
		for _, role := range deployment.pd.mode.Roles {
			units[role] = append([]planning.PDUnit(nil), pd.Units(role)...)
		}
	} else {
		units[""] = planning.ReplicaUnitsOf(dep, deploymentNodeOrder(deployment))
	}
	return units
}

// writtenUnits reads the deployment's row back after a write of its units,
// with its units by role, as the next pass reads them; nil when it cannot.
func (c *Controller) writtenUnits(depID uint, deployment *unitDeployment) (*store.Deployment, map[string][]planning.PDUnit) {
	written, err := c.store.GetDeployment(depID)
	if err != nil {
		return nil, nil
	}
	var pd *planning.PDPlacement
	if deployment.pd != nil {
		if pd, err = planning.PDOf(written.Placement); err != nil || pd == nil {
			return nil, nil
		}
	}
	return written, placedUnits(written, deployment, pd)
}

// unitRunning reports whether the unit at index of role has a running leader.
func unitRunning(match planning.UnitMatch, role string, index int) bool {
	for _, slot := range match.Slots {
		if slot.Unit.Role == role && slot.Unit.Index == index {
			return slot.Inst != nil && slot.Inst.State == proto.InstRunning
		}
	}
	return false
}

func sameUnit(a, b planning.PDUnit) bool {
	ra, rb := a.Ranks(), b.Ranks()
	if len(ra) != len(rb) {
		return false
	}
	for i := range ra {
		if ra[i].NodeUUID != rb[i].NodeUUID {
			return false
		}
	}
	return true
}

// recordNoCandidate says, at most every ten minutes, that a lost node's ranks
// found no node to move to.
func (c *Controller) recordNoCandidate(dep *store.Deployment, lost map[string]bool, deployment *unitDeployment, facts planning.UnitSuggestFacts) {
	c.failover.mu.Lock()
	if c.failover.noneSince == nil {
		c.failover.noneSince = map[uint]time.Time{}
	}
	last := c.failover.noneSince[dep.ID]
	now := c.now()
	if !last.IsZero() && now.Sub(last) < nodeReplaceNoCandidateRepeat {
		c.failover.mu.Unlock()
		c.q.addAfter(depKey(dep.ID), time.Minute)
		return
	}
	c.failover.noneSince[dep.ID] = now
	c.failover.mu.Unlock()
	uuids := make([]string, 0, len(lost))
	for uuid := range lost {
		uuids = append(uuids, uuid)
	}
	sort.Strings(uuids)
	names := make([]string, 0, len(uuids))
	for _, uuid := range uuids {
		names = append(names, c.nodeName(deployment, uuid))
	}
	params := map[string]any{"nodes": names, store.EventParamNodeUUIDs: uuids}
	// Nodes left out only because their kernel hangs UCX are the ones the
	// operator can bring back: name them (planning.UCXNetlinkBlocks). Read
	// here, after the throttle, so a deployment that keeps finding none does
	// not walk the nodes again on every pass.
	if _, counts := planning.SuggestUnitGroups(facts); counts.UCXNetlink > 0 {
		params["ucx_netlink_hang"] = counts.UCXNetlink
		params["ucx_netlink_nodes"] = counts.UCXNetlinkNodes
	}
	c.store.AddDeploymentEventCode(dep.TenantID, dep.ID, nodeReplaceEventKind, EventNodeReplaceNoCandidate, params)
	c.q.addAfter(depKey(dep.ID), time.Minute)
}

// deploymentNodeOrder is the deployment's nodes in stored order, by UUID.
func deploymentNodeOrder(deployment *unitDeployment) []string {
	out := make([]string, 0, len(deployment.members))
	for _, node := range deployment.members {
		out = append(out, node.UUID)
	}
	return out
}

func (c *Controller) nodeName(deployment *unitDeployment, uuid string) string {
	if node := deployment.nodes[uuid]; node != nil {
		return node.DisplayName()
	}
	// A replacement node is usually not one the deployment already ran on.
	if node, err := c.store.NodeByUUID(uuid); err == nil {
		return node.DisplayName()
	}
	return uuid
}

// nodeUUIDList is the node UUIDs a scheduling event concerns
// (store.EventParamNodeUUIDs), in the order given, each once and none empty.
func nodeUUIDList(uuids ...string) []string {
	out := make([]string, 0, len(uuids))
	for _, uuid := range uuids {
		if uuid != "" && !slices.Contains(out, uuid) {
			out = append(out, uuid)
		}
	}
	return out
}

// rankUUIDs is the node UUID of each of a unit's ranks.
func rankUUIDs(unit planning.PDUnit) []string {
	out := make([]string, 0, 1+len(unit.Followers))
	for _, rank := range unit.Ranks() {
		out = append(out, rank.NodeUUID)
	}
	return out
}
