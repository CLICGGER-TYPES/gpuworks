package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// Scaling a multi-node or PD deployment the platform places: the request
// says how many replicas (or units) and may name nodes for the first
// placement of the new ones; the server picks the rest the way a create does
// (deployments_auto_units.go). A named node that cannot take its rank now is
// refused, as a single-node replica's is.

// scaling is the replica scaling the handlers share with the automation
// (planning.Scaling).
func (a *apiHandlers) scaling() planning.Scaling {
	return planning.Scaling{Store: a.d.Store, Resolve: a.networks().Resolve, Online: a.d.Online, UCXNetlinkHang: a.ucxNetlinkHangOf()}
}

// setPlacementMode answers PUT /deployments/{id}/placement-mode
// (deployment.Settings.SetPlacementMode).
func (a *apiHandlers) setPlacementMode(w http.ResponseWriter, r *http.Request) {
	settings, ok := a.settingsOf(w, r)
	if !ok {
		return
	}
	var req dto.PlacementModeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	dep, err := settings.SetPlacementMode(req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, dep))
}
