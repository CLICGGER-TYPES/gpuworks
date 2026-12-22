package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// setNodeReplacement answers PUT /deployments/{id}/node-replacement
// (deployment.Settings.SetNodeReplacement) with the setting as stored.
func (a *apiHandlers) setNodeReplacement(w http.ResponseWriter, r *http.Request) {
	settings, ok := a.settingsOf(w, r)
	if !ok {
		return
	}
	var req dto.NodeReplacement
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := settings.SetNodeReplacement(req); err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}
