package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// A deployment's tokenize switch says whether the gateway forwards
// /v1/tokenize and /v1/detokenize to its engine (docs/reference/openai-gateway.md).
// It is open unless turned off; a change restarts nothing, the gateway's route
// table picks it up.

// setTokenize answers PUT /deployments/{id}/tokenize
// (deployment.Settings.SetTokenize).
func (a *apiHandlers) setTokenize(w http.ResponseWriter, r *http.Request) {
	settings, ok := a.settingsOf(w, r)
	if !ok {
		return
	}
	var req dto.TokenizeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	dep, err := settings.SetTokenize(req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, dep))
}
