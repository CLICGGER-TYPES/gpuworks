package app

import (
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Overlaps are the cards charged more than they hold with replicas of two or
// more sleepable deployments that share cards by yield policy awake on them
// (planning.Overcommitted), one holder per deployment. With on nil it reads
// the sharing deployments (cached by the store) and their instances, of
// which only the rows written since the last such look are read again
// (planning.OverlapLook); otherwise only the deployments then on those cards,
// and only those cards. A node's ledger is read only for a node with such a
// card. Sharing deployments are single-node, so an instance is a whole
// replica.
func (a *residencyAdapter) Overlaps(on []automation.Overlap) ([]automation.Overlap, error) {
	sharing, err := a.store.SharingDeployments()
	if err != nil || len(sharing) < 2 {
		return nil, err
	}
	var only map[planning.Card]bool
	var holders map[uint]bool
	if on != nil {
		only, holders = map[planning.Card]bool{}, map[uint]bool{}
		for _, o := range on {
			only[planning.Card{NodeID: o.NodeID, Index: o.GPU}] = true
			for _, h := range o.Holders {
				holders[h.DeploymentID] = true
			}
		}
	}
	deps := make(map[uint]*store.Deployment, len(sharing))
	ids := make([]uint, 0, len(sharing))
	for i := range sharing {
		if sharing[i].Sleepable && (holders == nil || holders[sharing[i].ID]) {
			deps[sharing[i].ID] = &sharing[i]
			ids = append(ids, sharing[i].ID)
		}
	}
	if len(ids) < 2 {
		return nil, nil
	}
	var overlaps []planning.CardOverlap
	if on == nil {
		overlaps, err = a.look.Overcommitted(a.store, a.orders.Sightings(), deps, ids, a.ledger, a.now())
	} else {
		var insts []store.Instance
		if insts, err = a.store.InstancesForDeployments(ids); err == nil {
			overlaps, err = planning.Overcommitted(a.store, a.orders.Sightings(), deps, insts, a.ledger, only, a.now())
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]automation.Overlap, 0, len(overlaps))
	for _, o := range overlaps {
		overlap := automation.Overlap{NodeID: o.Card.NodeID, GPU: o.Card.Index}
		for _, m := range o.Members {
			overlap.Holders = append(overlap.Holders, automation.Holder{
				DeploymentID: m.Deployment.ID, Name: m.Deployment.Name, Policy: m.Deployment.Policy(),
				Instances: m.Instances, Starting: m.Starting, Waking: m.Waking,
			})
		}
		out = append(out, overlap)
	}
	return out, nil
}

// ledger is a node's GPU ledger (planning.GPUAllocations).
func (a *residencyAdapter) ledger(nodeID uint) (map[int]planning.GPUAllocation, error) {
	node, err := a.store.NodeByID(nodeID)
	if err != nil {
		return nil, err
	}
	return planning.GPUAllocations(a.store, node), nil
}
