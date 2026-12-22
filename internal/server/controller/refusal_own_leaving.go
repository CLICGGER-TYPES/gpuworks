package controller

import (
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// waitsForItsOwnLeaving reports whether a refusal about to be recorded is the
// deployment waiting for its own instance to give back its cards: the
// refusal is for want of cards on a node (cardsTakenOn), and an instance of
// the same deployment that is on its way out - draining, or retired and not
// yet confirmed gone - still holds cards there. That is a rolling restart, a
// scale-down or a move going as planned: its replacement is placed when the
// cards come back, so nothing is recorded (GWKS-881). A refusal that names
// no node, or a reason the leaving instance would not lift, is recorded as
// ever. It reads the deployment's instances only when a refusal would be
// written, which recordRefusalAs throttles to one per window.
//
// A removal its agent never confirms keeps the refusal unrecorded for as
// long as the instance stays removing; the instance itself shows removing
// and why, so the wait is not hidden.
func (c *Controller) waitsForItsOwnLeaving(dep *store.Deployment, reason scheduler.Reason, at *rankPlace) bool {
	nodes := cardsTakenOn(reason, at)
	if len(nodes) == 0 {
		return false
	}
	insts, err := c.store.InstancesForDeployment(dep.ID)
	if err != nil {
		return false
	}
	var leaving []string
	for _, inst := range insts {
		if leavesHoldingCards(inst.State) {
			leaving = append(leaving, inst.UUID)
		}
	}
	if len(leaving) == 0 {
		return false
	}
	holders, err := c.store.NodeUUIDsOfInstances(leaving)
	if err != nil {
		return false
	}
	for _, uuid := range holders {
		if nodes[uuid] {
			return true
		}
	}
	return false
}

// leavesHoldingCards is an instance on its way out that still holds its cards
// in its node's ledger (holdsCards): draining, or retired and waiting for its
// agent to confirm the container gone.
func leavesHoldingCards(state string) bool {
	switch state {
	case proto.InstDraining, proto.InstRemoving, proto.InstPendingRemoval:
		return true
	}
	return false
}

// cardsTakenOn are the nodes, by UUID, that refused for want of cards
// (scheduler.CardsTaken): the rank's node, or each of a pool's closest
// candidates that refused so.
func cardsTakenOn(reason scheduler.Reason, at *rankPlace) map[string]bool {
	nodes := map[string]bool{}
	if at != nil && at.Node != nil && scheduler.CardsTaken(reason) {
		nodes[at.Node.UUID] = true
	}
	if reason.Code == scheduler.ReasonPoolNoFit {
		closest, _ := reason.Params["closest"].([]map[string]any)
		for _, candidate := range closest {
			uuid, _ := candidate["node"].(string)
			refusal, _ := candidate["reason"].(scheduler.Reason)
			if uuid != "" && scheduler.CardsTaken(refusal) {
				nodes[uuid] = true
			}
		}
	}
	return nodes
}
