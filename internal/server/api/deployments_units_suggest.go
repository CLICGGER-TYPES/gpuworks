package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// suggestUnit answers POST /deployments/{id}/units/suggest with the nodes
// proposed for one more replica of a multi-node deployment, for the operator
// to confirm in the replica editor (deployment.UnitSuggestions).
func (a *apiHandlers) suggestUnit(w http.ResponseWriter, r *http.Request) {
	networks := a.networks()
	suggestion, err := deployment.NewUnitSuggestions(deployment.UnitSuggestionDeps{
		Read: a.inTenant(r), Store: a.d.Store, Networks: networks, Trials: deployment.LaunchTrials{Store: a.d.Store, Networks: networks},
		Online: a.d.Online, UCXNetlinkHang: a.ucxNetlinkHangOf(),
	}).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var req dto.UnitSuggestRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	proposal, err := suggestion.Propose(r.Context(), req.Units)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, unitSuggestion(proposal))
}

func unitSuggestion(proposal *deployment.UnitProposal) dto.UnitSuggestion {
	if proposal.Reason != nil {
		return dto.UnitSuggestion{Reason: proposal.Reason}
	}
	unit := &dto.UnitInput{}
	out := dto.UnitSuggestion{Unit: unit, Arch: proposal.Arch, Network: &dto.DeploymentNetworkBrief{ID: proposal.Network.ID, Name: proposal.Network.Name}}
	for i, rank := range proposal.Ranks {
		if i == 0 {
			unit.NodeUUID = rank.Node.UUID
		} else {
			unit.Followers = append(unit.Followers, dto.UnitRankInput{NodeUUID: rank.Node.UUID})
		}
		out.Nodes = append(out.Nodes, dto.UnitSuggestedNode{UUID: rank.Node.UUID, Name: nodeDisplayName(rank.Node), FreeGPUs: rank.FreeGPUs, Model: modelLocalityNames[rank.Model]})
	}
	return out
}

// onlineOf is the deployment handlers' online check, or the nodes' stored
// state when the server runs without a hub.
func (a *apiHandlers) onlineOf(nodes []store.Node) func(string) bool {
	if a.d.Online != nil {
		return a.d.Online
	}
	return planning.StoredOnline(nodes)
}
