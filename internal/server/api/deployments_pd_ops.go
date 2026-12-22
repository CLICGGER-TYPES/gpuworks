package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// pdUpdateRequest is PUT /deployments/{id}/pd: each role's units and the
// gateway fallback may change while the deployment runs. What an instance
// was launched with (mode, a role's TP and PP, the KV load failure policy) may
// not:
// changing it means new instances, which is a clone.
type pdUpdateRequest struct {
	Mode          string                     `json:"mode,omitempty"`
	Roles         map[string]planning.PDRole `json:"roles,omitempty"`
	KVLoadFailure string                     `json:"kv_load_failure,omitempty"`
	Fallback      *string                    `json:"fallback,omitempty"`
}

// updatePD answers PUT /deployments/{id}/pd with the deployment as it is once
// its roles and fallback are changed (deployment.PDChanges).
func (a *apiHandlers) updatePD(w http.ResponseWriter, r *http.Request) {
	change, err := deployment.NewPDChanges(a.inTenant(r), a.d.Store, a.scaling()).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var req pdUpdateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	updated, err := change.Apply(planning.PDUpdate(req), platformGrowthRefusal(r.Context()), a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, updated))
}
