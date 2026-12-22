package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// replicasRequest is PUT /deployments/{id}/replicas, the one scaling entry of
// an ordinary deployment. A single-node deployment sends a count and, when it
// shrinks, may name the instances whose replicas go (the rest is the
// controller's pick: not yet ready first, then the newest). A multi-node
// deployment lists every replica it wants, each a leader node and its
// follower nodes in rank order; a replica left out drains and goes. PD scales
// its roles with PUT /deployments/{id}/pd instead. A single-node deployment
// that grows may name in PlaceOn the nodes its new replicas start on first
// (lifecycle.Orders.HintPlacement): only where they first start, afterwards
// they are ordinary replicas.
type replicasRequest struct {
	Replicas *int              `json:"replicas,omitempty"`
	Remove   []string          `json:"remove,omitempty"`
	Units    []planning.PDUnit `json:"units,omitempty"`
	PlaceOn  []string          `json:"place_on,omitempty"`
}

// scaleReplicas answers PUT /deployments/{id}/replicas with the deployment as
// it is once its replicas are changed (deployment.ReplicaChanges).
func (a *apiHandlers) scaleReplicas(w http.ResponseWriter, r *http.Request) {
	change, err := deployment.NewReplicaChanges(deployment.ReplicaDeps{
		Read: a.inTenant(r), Store: a.d.Store, Scaling: a.scaling(), Checks: a.deployments(), Hints: a.orders(),
		Match: a.deploymentUnitMatch, Online: a.d.Online, Resolve: a.networks().Resolve,
	}).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var req replicasRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	scaled, err := change.Apply(r.Context(), deployment.ReplicasWanted(req), platformReducingRefusal(r.Context()), a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, scaled))
}

// replicaUnitsDTO is a multi-node deployment's replicas as the response lists
// them: each one's leader and follower nodes, named, with its spent retry
// budget; the shape a PD role's units take.
func replicaUnitsDTO(rows deployment.Rows, d *store.Deployment, view replicaView) []dto.DeploymentPDUnit {
	replicas := planning.ReplicaUnitsOf(d, view.ordered)
	out := make([]dto.DeploymentPDUnit, 0, len(replicas))
	for index, unit := range replicas {
		item := dto.DeploymentPDUnit{NodeUUID: unit.NodeUUID, NodeName: view.names[unit.NodeUUID]}
		if index < len(view.Match.Slots) {
			slot := view.Match.Slots[index]
			unitAttempts(rows, &item, slot, view.Match.Failed[slot.Key])
		}
		for _, rank := range unit.Followers {
			item.Followers = append(item.Followers, dto.DeploymentPDRank{NodeUUID: rank.NodeUUID, NodeName: view.names[rank.NodeUUID]})
		}
		out = append(out, item)
	}
	return out
}
