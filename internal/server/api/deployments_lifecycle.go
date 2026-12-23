package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
)

// startDeployment answers POST /deployments/{id}/start with the deployment
// as it is once started (deployment.Starter).
func (a *apiHandlers) startDeployment(w http.ResponseWriter, r *http.Request) {
	started, err := deployment.NewStarter(a.inTenant(r), a.d.Store, a.deployments()).Start(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, started))
}

// restartRequest is POST /deployments/{id}/restart's optional body: the
// strategy, deployment.RestartRolling when it names none.
type restartRequest struct {
	Strategy string `json:"strategy,omitempty"`
}

// restartDeployment answers POST /deployments/{id}/restart with the
// deployment as it is once the restart is asked for (deployment.Restarts).
func (a *apiHandlers) restartDeployment(w http.ResponseWriter, r *http.Request) {
	restart, err := deployment.NewRestarts(a.inTenant(r), a.d.Store, a.deploymentUnitMatch).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var req restartRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Optional: true}) {
		return
	}
	restarted, err := restart.Run(req.Strategy, a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, a.deploymentAnswer(r, restarted))
}
