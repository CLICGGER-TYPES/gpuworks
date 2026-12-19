package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// sighted is a node as the offline clocks read it: last seen no earlier than
// the moment this server began watching (Controller.watchingSince).
func (c *Controller) sighted(node *store.Node) *store.Node {
	if node == nil || node.LastSeenAt == nil || c.watchingSince.IsZero() || !node.LastSeenAt.Before(c.watchingSince) {
		return node
	}
	seen := *node
	at := c.watchingSince
	seen.LastSeenAt = &at
	return &seen
}

func (c *Controller) offlineGraceRemaining(node *store.Node, now time.Time) time.Duration {
	node = c.sighted(node)
	if c.offlineGrace <= 0 || node == nil || node.LastSeenAt == nil {
		return 0
	}
	remaining := node.LastSeenAt.Add(c.offlineGrace).Sub(now)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// pushRemoveOnline asks the online nodes to remove these instances and skips
// the offline ones: an offline node cannot acknowledge a removal, so its rows
// stay removing (settleRetiring) and are pushed again once it reconnects.
func (c *Controller) pushRemoveOnline(insts []store.Instance, removed []string) error {
	byNode := map[string][]string{}
	for _, uuid := range removed {
		for _, inst := range insts {
			if inst.UUID != uuid {
				continue
			}
			if node, err := c.store.NodeByID(inst.NodeID); err == nil {
				byNode[node.UUID] = append(byNode[node.UUID], uuid)
			}
		}
	}
	for nodeUUID, ids := range byNode {
		if !c.hub.Online(nodeUUID) {
			c.log.Info("distributed cleanup deferred to orphan reconciliation", "node", nodeUUID, "instances", ids)
			continue
		}
		if err := c.pushRemoveInstances(nodeUUID, ids); err != nil {
			return err
		}
	}
	return nil
}

// deploymentNodes loads the deployment's stored nodes in order. A node that no
// longer exists is left out; any other read failure fails the pass, since
// matching instances against a partial node set would read healthy replicas
// as unclaimed and drain them.
func (c *Controller) deploymentNodes(dep *store.Deployment) ([]*store.Node, error) {
	ids := dep.NodeIDList()
	out := make([]*store.Node, 0, len(ids))
	for _, id := range ids {
		n, err := c.store.NodeByID(id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("deployment %d node %d: %w", dep.ID, id, err)
		}
		out = append(out, n)
	}
	return out, nil
}

// matchDeploymentRequirements rechecks the deployment's node requirements
// against a node the controller is about to schedule on. The api checks them
// when the request arrives; a label edit, a card swap or a network change in
// between must stop the launch rather than deploy onto a node the deployment
// excludes. Both the single-node and the distributed reconcile path call
// this, so they cannot drift apart. A node's networks are resolved only when
// a requirement names one; a resolution that cannot be read leaves every
// network requirement unmet.
func (c *Controller) matchDeploymentRequirements(deployment *unitDeployment, node *store.Node) error {
	resolve := func([]store.Node) (netplan.Resolution, error) { return c.networks.NodeNetworks(node.ID) }
	facts := planning.LoadNodeFacts(c.store, resolve, []store.Node{*node}, deployment.requirements)
	if err := planning.MatchRequirements(node, facts, deployment.requirements); err != nil {
		return fmt.Errorf("deployment %d: %w", deployment.dep.ID, err)
	}
	return nil
}

func (c *Controller) pushRemoveByNode(insts []store.Instance, removed []string) error {
	byNode := map[string][]string{}
	for _, uuid := range removed {
		for _, inst := range insts {
			if inst.UUID != uuid {
				continue
			}
			if n, err := c.store.NodeByID(inst.NodeID); err == nil {
				byNode[n.UUID] = append(byNode[n.UUID], uuid)
			}
		}
	}
	for node, ids := range byNode {
		if err := c.pushRemoveInstances(node, ids); err != nil {
			return err
		}
	}
	return nil
}

// unitNodes picks the node of every rank of a unit to launch: a pool
// replica's from its candidate pool (pickPoolNode) unless it is recovered on
// the node it failed on (recoverInPlace), any other rank's own node, or the
// first of its candidates that may run it, which for a recovery (rec) may be
// a node only a scheduling holder holds that the rank ran on (takesUnit). A node that no longer
// satisfies the deployment's node requirements is rejected and recorded, and
// the next candidate is tried, as is a held node when the recovery has the
// rank on record on another candidate; a unit waits while a node it needs is
// offline.
func (c *Controller) unitNodes(ctx context.Context, dep *store.Deployment, deployment *unitDeployment, model *store.Model, unit planning.Unit, rec *replicaRecovery) ([]*store.Node, bool) {
	if unit.Pool() {
		if node, ok := c.recoverInPlace(ctx, deployment, model, rec); ok {
			return []*store.Node{node}, true
		}
		node, ok := c.pickPoolNode(ctx, deployment, model)
		if !ok {
			return nil, false
		}
		return []*store.Node{node}, true
	}
	out := make([]*store.Node, 0, len(unit.Ranks))
	for index, rank := range unit.Ranks {
		var picked, refused *store.Node
		rejected := false
		for _, uuid := range rank.Nodes {
			node := deployment.nodes[uuid]
			if node == nil {
				continue
			}
			if err := c.matchDeploymentRequirements(deployment, node); err != nil {
				if !deployment.refused {
					c.recordUnschedulable(dep, scheduler.Reason{Code: scheduler.ReasonPlacementRejected, Params: map[string]any{"detail": err.Error()}})
					deployment.refused = true
				}
				rejected = true
				continue
			}
			if !takesUnit(node, rec, index, rank.Nodes) {
				if ran, ok := rec.rankNode(index); ok && ran != node.UUID {
					// The rank ran on another candidate: that one may take it.
					if refused == nil {
						refused = node
					}
					continue
				}
				if !deployment.refused {
					c.recordUnschedulable(dep, scheduler.Reason{Code: scheduler.ReasonNodeCordoned, Params: map[string]any{"node": node.DisplayName()}})
					deployment.refused = true
				}
				return nil, false
			}
			if !c.hub.Online(node.UUID) {
				c.log.Debug("deployment waiting: node offline", "dep", dep.ID, "node", node.UUID)
				c.recordUnitWait(dep, deployment, waitingStageNodeOffline, node.DisplayName())
				return nil, false
			}
			// A rank named on a node whose driver the platform's image
			// cannot start on waits with that node's driver, rather than
			// pulling the image and failing there.
			if refusal := c.hardDriverRefusal(deployment, node); refusal != nil {
				if !deployment.refused {
					c.recordUnschedulable(dep, *refusal)
					deployment.refused = true
				}
				return nil, false
			}
			picked = node
			break
		}
		if picked == nil {
			if refused != nil {
				if !deployment.refused {
					c.recordUnschedulable(dep, scheduler.Reason{Code: scheduler.ReasonNodeCordoned, Params: map[string]any{"node": refused.DisplayName()}})
					deployment.refused = true
				}
				return nil, false
			}
			// A candidate that failed the requirements was recorded as that;
			// only nodes gone from the placement are missing.
			if !rejected {
				c.recordUnitWait(dep, deployment, waitingStageNodeMissing, strings.Join(rank.Nodes, ", "))
			}
			return nil, false
		}
		out = append(out, picked)
	}
	return out, true
}
