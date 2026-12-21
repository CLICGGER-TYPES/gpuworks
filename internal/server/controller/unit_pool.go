package controller

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/deploy"

	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// poolTrialBudget is how many candidates one pass plans in full
// (planning.PoolTrialBudget).
const poolTrialBudget = planning.PoolTrialBudget

// poolRefusalMemory is how long a candidate whose trial refused a replica is
// tried after every other candidate by later passes. It is what moves the search down the ranking
// instead of re-planning the same best candidates forever when their room
// was only estimated; it is short, so a node that frees up is tried again
// soon.
const poolRefusalMemory = 2 * time.Minute

// poolClosest is how many refused candidates a pass records: the nodes
// nearest to running a replica, which the deployment's status names.
const poolClosest = 3

// unitPool is a deployment's candidate pool for one reconcile pass: read once
// when a replica first needs a node, and kept current as the pass places
// replicas.
type unitPool struct {
	*planning.Pool
	nodes int
	need  int
	// pinned are the cards an operator pinned the deployment's replicas to
	// (planning.Placement.OperatorPinned), nil when the scheduler picks them.
	pinned []int
}

// poolOf builds the deployment's candidate pool (planning.BuildPool) from
// bulk reads - nodes with their GPUs, which GPUs awake instances hold, the
// model's files, the networks when a requirement names one - never one query
// per node.
func (c *Controller) poolOf(deployment *unitDeployment, model *store.Model) (*unitPool, error) {
	if deployment.pool != nil {
		return deployment.pool, nil
	}
	dep := deployment.dep
	nodes, others, err := c.poolNodes(deployment.requirements)
	if err != nil {
		return nil, err
	}
	held, err := planning.HeldGPUs(c.store, dep.YieldPolicy)
	if err != nil {
		return nil, err
	}
	files, err := c.poolModelFiles(model.ID, nodes, others)
	if err != nil {
		return nil, err
	}
	// Unresolvable networks or unreadable storages leave their requirements
	// unmet.
	facts := planning.LoadNodeFacts(c.store, c.networks.Resolve, nodes, deployment.requirements)
	placement, err := planning.ParsePlacement(dep.Placement)
	if err != nil {
		return nil, err
	}
	need := planning.ReplicaGPUNeed(dep)
	admission := planning.TargetRefusalFor(dep, deployment.requirements, func() (*store.Model, error) { return model, nil }, c.hub.Online)
	// The image's catalog row is read only when a node gets as far as the
	// driver floor (ADR 0019, 2026-12-02 amendment), once per pass.
	var floorErr error
	pool := &unitPool{nodes: len(nodes) + others, need: need, Pool: planning.BuildPool(planning.PoolFacts{
		Nodes: nodes, Held: held, Files: files, Facts: facts, Instances: deployment.insts,
		Online: c.hub.Online, Requirements: deployment.requirements, Strategy: dep.PlacementStrategy, Need: need, Placement: placement,
		TargetRefusal: admission.Refusal,
		DriverFloor: func() *deploy.DriverFloor {
			floor, err := c.driverFloor(deployment)
			floorErr = err
			return floor
		},
	})}
	if err := admission.Err(); err != nil {
		return nil, err
	}
	if floorErr != nil {
		return nil, floorErr
	}
	if placement.OperatorPinned() {
		pool.pinned = placement.GPUIndexes
	}
	if others > 0 {
		// The nodes left unread fail the node requirement, as BuildPool would
		// have counted them.
		pool.Counts[planning.PoolUnmet] += others
		pool.UnmetByKey[nodelabel.KeyNode] += others
	}
	deployment.pool = pool
	return pool, nil
}

// poolModelFiles reads the model's files the pool ranks by: those on its
// nodes. A pool narrowed to named nodes (others > 0) reads only theirs.
func (c *Controller) poolModelFiles(modelID uint, nodes []store.Node, others int) ([]store.ModelFile, error) {
	if others == 0 {
		return c.store.ModelFilesForModel(modelID)
	}
	ids := make([]uint, 0, len(nodes))
	for i := range nodes {
		ids = append(ids, nodes[i].ID)
	}
	return c.store.ModelFilesForModelOnNodes(modelID, ids)
}

// poolNodes reads the nodes a pool can hold. A deployment pinned to named
// nodes reads only those: every other node fails its node requirement, so
// reading a whole fleet on each pass (a 1000-node fleet of pinned
// deployments reconciles thousands of times) would only count them. others
// is how many nodes were left unread.
func (c *Controller) poolNodes(reqs nodelabel.Requirements) (nodes []store.Node, others int, err error) {
	named := reqs[nodelabel.KeyNode]
	if len(named) == 0 {
		nodes, err = c.store.FleetNodes()
		return nodes, 0, err
	}
	if nodes, err = c.store.NodesByUUID(named); err != nil {
		return nil, 0, err
	}
	total, err := c.store.CountNodes()
	if err != nil {
		return nil, 0, err
	}
	return nodes, max(total-len(nodes), 0), nil
}

// pickPoolNode picks the node a pool replica starts on: the best-ranked
// candidate whose trial plan - the same preview the deploy form's automatic
// placement runs - has room, trying at most poolTrialBudget candidates, those
// refused within poolRefusalMemory last. When none has room the
// pass records why, once per timeout window like any unschedulable reason,
// and the replica waits; nothing is written. A candidate that fits once the
// deployments sharing its cards give them up is waited on only when none
// fits outright. The pick is counted against the
// candidate at once, so the pass's next replica ranks the pool as it will be.
func (c *Controller) pickPoolNode(ctx context.Context, deployment *unitDeployment, model *store.Model) (*store.Node, bool) {
	dep := deployment.dep
	pool, err := c.poolOf(deployment, model)
	if err != nil {
		c.log.Warn("deployment candidate pool", "dep", dep.ID, "err", err)
		c.recordWaitingOnNode(dep, waitingStagePool, "")
		return nil, false
	}
	if len(pool.Ranked) == 0 && pool.DriverRefusal == nil {
		pool.DriverRefusal = deployment.driverFloor.recovery
	}
	if len(pool.Ranked) == 0 && pool.DriverRefusal != nil {
		// A node that passed every other check and is left out only for its
		// driver says more than the counts: the deployment shows that node's
		// driver and what the image needs, and waits for a driver upgrade
		// instead of pulling an image that cannot start.
		c.recordUnschedulable(dep, *pool.DriverRefusal)
		c.pool.wait(dep.ID, c.now())
		return nil, false
	}
	if len(pool.Ranked) == 0 {
		params := map[string]any{"nodes": pool.nodes, "unmet": pool.Counts[planning.PoolUnmet], "cordoned": pool.Counts[planning.PoolCordoned], "offline": pool.Counts[planning.PoolOffline]}
		if pool.UnmetDetail != "" {
			params["detail"] = pool.UnmetDetail
		}
		c.recordUnschedulable(dep, scheduler.Reason{Code: scheduler.ReasonPoolEmpty, Params: params})
		c.pool.wait(dep.ID, c.now())
		return nil, false
	}
	// Candidates refused within poolRefusalMemory go to the back of the
	// line rather than out of it: they are what a long pool skips to reach
	// untried ones, and what a short pool still plans every pass, so a
	// pinned replica starts the moment its one node has room.
	order := make([]int, 0, len(pool.Ranked))
	var refusedRecently []int
	for index := range pool.Ranked {
		if c.pool.refusedRecently(dep.ID, pool.Ranked[index].Node.ID, c.now()) {
			refusedRecently = append(refusedRecently, index)
			continue
		}
		order = append(order, index)
	}
	order = append(order, refusedRecently...)
	// A replica an operator asked to start on a named node tries it first,
	// once (lifecycle.Orders.HintPlacement).
	hinted, hasHint := c.orders.NextPlacementHint(dep.ID)
	if hasHint {
		for i, index := range order {
			if pool.Ranked[index].Node.UUID == hinted {
				order = append(append([]int{index}, order[:i]...), order[i+1:]...)
				break
			}
		}
		c.orders.ConsumePlacementHint(dep.ID, hinted)
	}
	// A replica waiting for the holders of cards on one node to yield
	// (placewait) is rechecked every placewait.Recheck: that node is tried
	// first, and while it still fits only once they yield the wait goes on
	// without re-planning the rest of the pool. Only when it no longer fits
	// even then does the search go on down the ranking.
	waitedFirst := false
	if !hasHint {
		if w, waiting := c.waits.Get(dep.ID, c.now()); waiting {
			for i, index := range order {
				if pool.Ranked[index].Node.ID == w.Cards.NodeID {
					order = append(append([]int{index}, order[:i]...), order[i+1:]...)
					waitedFirst = true
					break
				}
			}
		}
	}
	tried := 0
	// closest are the candidates refused this pass, best first: what the
	// deployment's status shows as the nodes nearest to running a replica.
	var closest []map[string]any
	// refusedFirst is the best refused candidate and its own refusal.
	var refusedFirst pinnedCards
	// yieldWait is the best candidate that fits once deployments sharing its
	// cards give them up: taken only when none fits outright.
	var yieldWait *scheduler.Reason
	var waitsFor *planning.LaunchYield
	take := func(index int) (*store.Node, bool) {
		candidate := &pool.Ranked[index]
		candidate.Replicas++
		candidate.FreeGPUs -= pool.need
		picked := candidate.Node
		pool.Ranked = planning.RankPool(pool.Ranked, dep.PlacementStrategy, pool.need)
		c.pool.settled(dep.ID)
		if floor := pool.DriverFallback; floor != nil {
			// No node met the user image's advisory floor: the replica runs
			// below it, and the deployment's timeline says so.
			if refusal := planning.DriverFloorRefusal(floor, picked); refusal != nil {
				c.store.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindSchedule, store.EventDeploymentDriverBelowFloor, refusal.Params)
			}
		}
		return picked, true
	}
	// A node that fits only by a pool-wide concession is kept while the
	// search looks for one that fits without it (planning.FitPicker).
	var picker planning.FitPicker[int]
	for _, index := range order {
		if tried == poolTrialBudget {
			break
		}
		candidate := &pool.Ranked[index]
		tried++
		refusal, yield, concessions, err := c.trialPoolNode(ctx, dep, candidate.Node, model)
		if err == nil && refusal == nil {
			// A node the operator named is taken when it fits: preferences
			// rank the nodes the scheduler chooses, not the operator's.
			if picker.Offer(index, concessions) || (hasHint && candidate.Node.UUID == hinted) {
				return take(index)
			}
			continue
		}
		if err != nil {
			c.log.Warn("candidate trial plan", "dep", dep.ID, "node", candidate.Node.UUID, "err", err)
			refusal = &scheduler.Reason{Code: scheduler.ReasonPlacementRejected, Params: map[string]any{"detail": err.Error()}}
		}
		if yield != nil {
			if yieldWait == nil {
				yieldWait, waitsFor = refusal, yield
			}
			if waitedFirst && tried == 1 {
				break
			}
			continue
		}
		c.pool.refuse(dep.ID, candidate.Node.ID, c.now())
		if len(closest) == 0 {
			refusedFirst = pinnedCards{node: candidate.Node, gpus: pool.pinned, refusal: *refusal}
		}
		if len(closest) < poolClosest {
			closest = append(closest, map[string]any{"node": candidate.Node.UUID, "name": candidate.Node.DisplayName(), "reason": *refusal})
		}
	}
	if index, ok := picker.Fallback(); ok {
		return take(index)
	}
	if yieldWait != nil {
		c.recordRefusal(dep, *yieldWait, waitsFor, nil)
		c.pool.wait(dep.ID, c.now())
		return nil, false
	}
	params := map[string]any{
		"candidates": len(pool.Ranked), "tried": tried,
		"busy": pool.Counts[planning.PoolBusy], "unmet": pool.Counts[planning.PoolUnmet], "cordoned": pool.Counts[planning.PoolCordoned], "offline": pool.Counts[planning.PoolOffline],
	}
	if len(closest) > 0 {
		// The best candidate's own reason, whole, so its figures and detail
		// reach the reader and not just its code.
		first := closest[0]["reason"].(scheduler.Reason)
		params["node"], params["first"], params["first_reason"], params["closest"] = closest[0]["name"], first.Code, first, closest
	}
	noFit := scheduler.Reason{Code: scheduler.ReasonPoolNoFit, Params: params}
	switch {
	case len(pool.Ranked) == 1 && len(closest) > 0:
		// A pool of one node is a deployment pinned to it. When its cards
		// are pinned too, the replicas past what they hold never start
		// there (GWKS-572), and a replica within them waits for whoever
		// holds them, whom the refusal names (GWKS-507).
		if short := pinnedReplicaShortfall(deployment, &pool.Ranked[0]); short != nil {
			c.recordUnschedulable(dep, short.Reason(pool.Ranked[0].Node))
			break
		}
		c.recordPinnedRefusal(dep, noFit, nil, refusedFirst)
	default:
		c.recordUnschedulable(dep, noFit)
	}
	c.pool.wait(dep.ID, c.now())
	return nil, false
}

// pinnedReplicaShortfall is the shortfall of a deployment whose replicas are
// more than the cards an operator pinned them to on its one node hold, once
// its replicas there take all the room those cards have
// (planning.DeploymentPinnedReplicaShortfall) on the candidate's node; nil
// otherwise. It reads nothing: the requirements, the candidate's node and its
// replicas there are the pass's.
func pinnedReplicaShortfall(deployment *unitDeployment, candidate *planning.PoolCandidate) *planning.PinnedReplicaShortfall {
	dep := deployment.dep
	short := planning.DeploymentPinnedReplicaShortfall(dep, deployment.requirements[nodelabel.KeyNode], max(dep.Replicas, 1)).On(candidate.Node)
	if short == nil || short.Room < 1 || candidate.Replicas < short.Room {
		return nil
	}
	return short
}

// trialPoolNode plans a replica on node as a preview: the estimate, the
// scheduler against the node's ledger and the template's hardware contract,
// without the model being there yet, a port reserved or anything written. A
// non-nil refusal is the scheduler's reason, or the model being stuck there;
// yield is what a refusal that waits for holders to yield waits for;
// concessions are the card preferences a fitting plan gave up.
func (c *Controller) trialPoolNode(ctx context.Context, dep *store.Deployment, node *store.Node, model *store.Model) (refusal *scheduler.Reason, yield *planning.LaunchYield, concessions []scheduler.Concession, err error) {
	// A node where the model is stuck would take the replica and then hold
	// it there; the pool passes it over until the model is sorted out.
	if refusal, err := c.modelUnavailable(dep, node, model, 0); refusal != nil || err != nil {
		return refusal, nil, nil, err
	}
	// The API port the deployment's own command states is the replica's
	// port or nothing: a node where it is taken is passed over for one
	// where it is free.
	if refusal, err := c.requestedPortRefusal(dep, node); refusal != nil || err != nil {
		return refusal, nil, nil, err
	}
	req, templateLayer, _, err := c.launchRequest(dep, node, model, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	topology, err := planning.RankTopology(node, nil, planning.GroupRank{Ranks: 1})
	if err != nil {
		return nil, nil, nil, err
	}
	req.Preview, req.Topology = true, topology
	plan, refusal, err := c.planInstanceLaunch(ctx, dep, node, req, templateLayer)
	if refusal == nil && err == nil && plan.Output.Fits() {
		concessions = plan.Output.Result.Plan.Concessions
	}
	return refusal, plan.YieldWait(refusal), concessions, err
}

// forgetPool drops what the controller remembers about a deployment's pool,
// for a deployment that is gone or whose requirements changed.
func (c *Controller) forgetPool(depID uint) {
	c.pool.forget(depID)
	c.waits.Done(depID)
}

// poolSettleBackoff is how long a deployment whose last pass found no node
// is left out of routine node status batches (settleNodeStatus). A pass
// over a thousand-node pool plans up to poolTrialBudget candidates; retrying
// every waiting deployment on every batch would keep the controller's one
// worker busy repeating refusals. Changes that can unblock a deployment
// directly - a node coming online, labels, edited requirements, its own
// instances - still reconcile it at once.
const poolSettleBackoff = 20 * time.Second
