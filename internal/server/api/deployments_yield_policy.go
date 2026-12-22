package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// setYieldPolicy answers PUT /deployments/{id}/yield-policy
// (deployment.Settings.SetYieldPolicy) with the policy as stored, naming the
// other idle-policy deployments on the same cards when the policy is idle.
func (a *apiHandlers) setYieldPolicy(w http.ResponseWriter, r *http.Request) {
	settings, ok := a.settingsOf(w, r)
	if !ok {
		return
	}
	var req dto.YieldPolicyRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	change, err := settings.SetYieldPolicy(req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	out := dto.YieldPolicyOf(change.Policy)
	out.IdleNeighbours = change.IdleNeighbours
	writeJSON(w, http.StatusOK, out)
}

// yieldPolicyDictionary answers the yield policies with their defaults,
// which parameters apply and the parameters' ranges, for a client's editor.
func (a *apiHandlers) yieldPolicyDictionary(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, dto.YieldPolicyDictionaryOf())
}
