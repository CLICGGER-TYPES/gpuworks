package planning

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	placementdoc "gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// MaxReplicas is how many replicas a deployment may run.
const MaxReplicas = 1024

// parseReplicaUnits reads the "units" list of a placement document: an
// ordinary multi-node deployment's replicas, each a leader node and its
// follower nodes in rank order, the same shape a PD role's units take.
func parseReplicaUnits(document map[string]any) ([]PDUnit, error) {
	raw, present := document["units"]
	if !present || raw == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("placement.units: %w", err)
	}
	var units []PDUnit
	if err := json.Unmarshal(encoded, &units); err != nil {
		return nil, fmt.Errorf("placement.units: %w", err)
	}
	return units, nil
}

// ReplicaUnitsOf reads a multi-node deployment's stored replicas and their
// normalized pins. Before replicas were listed, the deployment had one over
// its stored node order. A single-node deployment has none.
func ReplicaUnitsOf(dep *store.Deployment, nodes []string) []PDUnit {
	if dep.NNodes <= 1 {
		return nil
	}
	if placement, err := ParsePlacement(dep.Placement); err == nil && len(placement.Units) > 0 {
		return storedUnits(placement.Units)
	}
	if len(nodes) == 0 {
		return nil
	}
	unit := PDUnit{NodeUUID: nodes[0]}
	for _, node := range nodes[1:] {
		unit.Followers = append(unit.Followers, PDRank{NodeUUID: node})
	}
	return []PDUnit{unit}
}

// onLaunchNode projects card indexes onto their owning host. Fleet previews
// can share a node between replicas; only choices on which they agree apply.
func (p Placement) onLaunchNode(node *store.Node, pinned string, nnodes int, original []uint) Placement {
	if p.PD != nil || node == nil {
		return p
	}
	if nnodes <= 1 {
		if pinned != "" && pinned == node.UUID {
			return p
		}
	} else if slices.Contains(original, node.ID) {
		if len(p.GPUIndexes) > 0 {
			return p
		}
		var first *PDRank
		for _, unit := range p.Units {
			for _, rank := range unit.Ranks() {
				if rank.NodeUUID != node.UUID {
					continue
				}
				if first != nil && (!slices.Equal(first.GPUIndexes, rank.GPUIndexes) || !slices.Equal(first.EchoedGPUIndexes, rank.EchoedGPUIndexes)) {
					return p
				}
				first = &rank
			}
		}
		if first != nil {
			return p.withRankCards(*first)
		}
	}
	p.GPUIndexes = nil
	return p.WithoutOperatorChoice()
}

func (p Placement) withRankCards(rank PDRank) Placement {
	p.GPUIndexes, p.operatorChose = rank.ReplicaPins()
	return p
}

// OnReplicaRank selects this replica's physical cards when two replicas
// share a host. A replacement host has no choice from the rank it replaces.
func (p Placement) OnReplicaRank(replica, index int, uuid string) Placement {
	if replica >= 0 && replica < len(p.Units) {
		ranks := p.Units[replica].Ranks()
		if index >= 0 && index < len(ranks) && ranks[index].NodeUUID == uuid && (len(ranks[index].GPUIndexes) > 0 || len(ranks[index].EchoedGPUIndexes) > 0) {
			return p.withRankCards(ranks[index])
		}
	}
	return p
}

// ReplicaUnitNodes are the nodes a list of multi-node replicas runs on, each
// once, in the order they first appear (the deployment's stored node list).
func ReplicaUnitNodes(units []PDUnit) []string {
	seen := map[string]bool{}
	var out []string
	for _, unit := range units {
		for _, rank := range unit.Ranks() {
			if rank.NodeUUID != "" && !seen[rank.NodeUUID] {
				seen[rank.NodeUUID] = true
				out = append(out, rank.NodeUUID)
			}
		}
	}
	return out
}

// replicaError is a product error about the replica at index (0-based),
// naming it the way the UI counts replicas (1-based).
func replicaError(code, fallback string, index int, params map[string]any) error {
	params["index"], params["replica"] = index, index+1
	return messages.NewProductError(code, fallback, params)
}

// PlanReplicaUnits checks the replicas a multi-node deployment is to list and
// returns every column the list decides. Each replica spans exactly the
// deployment's rank count on distinct known nodes, keeps any previously chosen cards on their hosts, and has its own leader node (a leader
// listens on the deployment's master port); the ranks listed on a node,
// whichever replicas they belong to, fit its GPUs. A replica the list adds or
// moves must also be on online nodes the deployment's node requirements
// admit (MatchRequirements, over resolved); one the deployment already lists,
// on the same nodes in the same order, is kept as it is, so a list can still
// be changed while a kept replica's node is down or its labels moved. nodes
// holds the named nodes the store knows, by UUID, with their GPUs.
func PlanReplicaUnits(dep *store.Deployment, reqs nodelabel.Requirements, facts NodeFacts, units []PDUnit, nodes map[string]*store.Node) (store.ReplicaUnitsPatch, error) {
	if len(units) > MaxReplicas {
		return store.ReplicaUnitsPatch{}, messages.NewProductError(messages.ErrorReplicasTooMany, fmt.Sprintf("replicas must be at most %d", MaxReplicas), map[string]any{"maximum": MaxReplicas})
	}
	placement, err := ParsePlacement(dep.Placement)
	if err != nil {
		return store.ReplicaUnitsPatch{}, err
	}
	spec, err := DeploymentParallelism(dep, placement)
	if err != nil {
		return store.ReplicaUnitsPatch{}, err
	}
	perRank, err := spec.GPUsPerNode()
	if err != nil {
		return store.ReplicaUnitsPatch{}, err
	}
	kept := listedReplicas(dep, placement, nodes)
	leaders := map[string]int{}
	demand := map[string]int{}
	for index, unit := range units {
		ranks := unit.Ranks()
		unchanged := kept[replicaNodesKey(ranks)]
		if len(ranks) != dep.NNodes {
			return store.ReplicaUnitsPatch{}, replicaError(messages.ErrorReplicaUnitRanks, "a replica spans the deployment's rank count", index, map[string]any{"ranks": len(ranks), "want": dep.NNodes})
		}
		seen := map[string]bool{}
		for _, rank := range ranks {
			node := nodes[rank.NodeUUID]
			if node == nil || seen[rank.NodeUUID] {
				return store.ReplicaUnitsPatch{}, replicaError(messages.ErrorReplicaUnitNode, "a replica's ranks run on distinct known nodes", index, map[string]any{"node": rank.NodeUUID})
			}
			seen[rank.NodeUUID] = true
			demand[rank.NodeUUID] += perRank
			if unchanged {
				continue
			}
			if node.State != store.NodeStateOnline {
				return store.ReplicaUnitsPatch{}, replicaError(messages.ErrorReplicaUnitNodeOffline, fmt.Sprintf("node %s is not online", node.DisplayName()), index, map[string]any{"node": node.DisplayName()})
			}
			if err := MatchRequirements(node, facts, reqs); err != nil {
				return store.ReplicaUnitsPatch{}, replicaError(messages.ErrorReplicaUnitRequirements, err.Error(), index, map[string]any{"node": node.DisplayName(), "detail": err.Error()})
			}
		}
		if !unchanged {
			if err := replicaVendorError(ranks, nodes, index); err != nil {
				return store.ReplicaUnitsPatch{}, err
			}
		}
		if other, taken := leaders[unit.NodeUUID]; taken {
			return store.ReplicaUnitsPatch{}, replicaError(messages.ErrorReplicaLeaderShared, "two replicas are led from one node", index, map[string]any{"node": unit.NodeUUID, "other": other, "other_replica": other + 1})
		}
		leaders[unit.NodeUUID] = index
	}
	order := ReplicaUnitNodes(units)
	for _, uuid := range order {
		if node := nodes[uuid]; demand[uuid] > node.GPUCount {
			return store.ReplicaUnitsPatch{}, messages.NewProductError(messages.ErrorReplicaUnitGPUsInsufficient, fmt.Sprintf("node %s has %d GPUs, the ranks listed on it need %d", node.DisplayName(), node.GPUCount, demand[uuid]), map[string]any{"node": node.DisplayName(), "available": node.GPUCount, "required": demand[uuid]})
		}
	}
	doc, err := StoredPlacementDocument(dep.Placement)
	if err != nil {
		return store.ReplicaUnitsPatch{}, err
	}
	if doc == nil {
		doc = &placementdoc.Document{}
	}
	// Project the old placement onto the new units before retiring the
	// top-level list. A physical card number is local to its host.
	previousUnits := doc.Units
	if len(previousUnits) == 0 {
		// Before replica lists were persisted, the stored node order was
		// the single replica. A removed node may be absent from this request.
		byID := make(map[uint]string, len(nodes))
		for uuid, node := range nodes {
			byID[node.ID] = uuid
		}
		var order []string
		for _, id := range dep.NodeIDList() {
			order = append(order, byID[id])
		}
		previousUnits = ReplicaUnitsOf(dep, order)
	}
	next := (&placementdoc.Document{Units: units}).Clone()
	byLeader := make(map[string][]PDRank, len(previousUnits))
	for _, unit := range previousUnits {
		byLeader[unit.NodeUUID] = unit.Ranks()
	}
	for i := range next.Units {
		unit := &next.Units[i]
		old := byLeader[unit.NodeUUID]
		// Reordering keeps the leader. A failover replacing the leader
		// keeps the replica's position.
		if old == nil && i < len(previousUnits) {
			previous := previousUnits[i]
			if _, keptElsewhere := leaders[previous.NodeUUID]; !keptElsewhere {
				old = previous.Ranks()
			}
		}
		for j, rank := range unit.Ranks() {
			var chosen, echoed []int
			for _, previous := range old {
				if previous.NodeUUID == rank.NodeUUID {
					chosen, echoed = doc.GPUs, doc.GPUIndexes
					if len(previous.GPUIndexes) > 0 || len(previous.EchoedGPUIndexes) > 0 {
						chosen, echoed = previous.GPUIndexes, previous.EchoedGPUIndexes
					}
					break
				}
			}
			if (len(rank.GPUIndexes) > 0 && !slices.Equal(rank.GPUIndexes, chosen)) || (len(rank.EchoedGPUIndexes) > 0 && !slices.Equal(rank.EchoedGPUIndexes, echoed)) {
				return store.ReplicaUnitsPatch{}, replicaError(messages.ErrorReplicaUnitGPUs, "a replica list cannot choose new cards", i, map[string]any{})
			}
			if j == 0 {
				unit.GPUIndexes, unit.EchoedGPUIndexes = chosen, echoed
			} else {
				unit.Followers[j-1].GPUIndexes, unit.Followers[j-1].EchoedGPUIndexes = chosen, echoed
			}
		}
	}
	doc.Units, doc.GPUs, doc.GPUIndexes = next.Units, nil, nil
	encoded, err := json.Marshal(doc)
	if err != nil {
		return store.ReplicaUnitsPatch{}, err
	}
	ids := make([]uint, 0, len(order))
	for _, uuid := range order {
		ids = append(ids, nodes[uuid].ID)
	}
	nodeIDs, err := json.Marshal(ids)
	if err != nil {
		return store.ReplicaUnitsPatch{}, err
	}
	return store.ReplicaUnitsPatch{From: dep.Placement, Placement: string(encoded), NodeIDs: string(nodeIDs), NodeID: ids[0], Replicas: len(units)}, nil
}

// listedReplicas are the replicas the deployment lists now, each by the
// nodes of its ranks in order: its placement's units, or for a deployment
// that predates them its node list read as one replica.
func listedReplicas(dep *store.Deployment, placement Placement, nodes map[string]*store.Node) map[string]bool {
	out := map[string]bool{}
	for _, unit := range placement.Units {
		out[replicaNodesKey(unit.Ranks())] = true
	}
	if len(placement.Units) > 0 {
		return out
	}
	byID := make(map[uint]string, len(nodes))
	for uuid, node := range nodes {
		byID[node.ID] = uuid
	}
	var ranks []PDRank
	for _, id := range dep.NodeIDList() {
		uuid, ok := byID[id]
		if !ok {
			return out
		}
		ranks = append(ranks, PDRank{NodeUUID: uuid})
	}
	if len(ranks) > 0 {
		out[replicaNodesKey(ranks)] = true
	}
	return out
}

// replicaNodesKey names a replica by the nodes of its ranks, in rank order.
func replicaNodesKey(ranks []PDRank) string {
	uuids := make([]string, 0, len(ranks))
	for _, rank := range ranks {
		uuids = append(uuids, rank.NodeUUID)
	}
	return strings.Join(uuids, "|")
}

// replicaVendorError refuses a replica the list adds or changes whose ranks
// span GPU vendors: they cannot form one collective group (ADR 0057,
// 2026-12-02 revision).
func replicaVendorError(ranks []PDRank, nodes map[string]*store.Node, index int) error {
	rankNodes := make([]*store.Node, len(ranks))
	for i, rank := range ranks {
		rankNodes[i] = nodes[rank.NodeUUID]
	}
	mismatch := ReplicaVendorMismatch(rankNodes)
	if mismatch == nil {
		return nil
	}
	return replicaError(messages.ErrorReplicaUnitVendorMismatch,
		fmt.Sprintf("node %s (rank %d) has %s GPUs, the replica's other ranks have %s: one replica cannot span GPU vendors", mismatch.Node.DisplayName(), mismatch.Rank, mismatch.Got, mismatch.Want),
		index, map[string]any{"rank": mismatch.Rank, "node": mismatch.Node.DisplayName(), "vendor": mismatch.Got, "expected_vendor": mismatch.Want})
}
