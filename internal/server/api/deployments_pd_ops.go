package api

import (
	"errors"
	"net/http"
	"sort"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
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

// pdDeployment loads a deployment and its PD placement.
func (a *apiHandlers) pdDeployment(w http.ResponseWriter, r *http.Request) (*store.Deployment, planning.Placement, bool) {
	dep, err := a.inTenant(r).Deployment(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return nil, planning.Placement{}, false
	}
	placement, err := planning.ParsePlacement(dep.Placement)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return nil, planning.Placement{}, false
	}
	if placement.PD == nil {
		writeProductError(w, http.StatusBadRequest, messages.ErrorPDNotPD, "deployment is not PD disaggregated", nil)
		return nil, planning.Placement{}, false
	}
	return dep, placement, true
}

// updatePD scales a PD deployment's roles and sets its fallback (plan phase
// 3). Removed units drain before their instances stop; a role the mode may
// empty (prefill) may go to zero and come back. Scaling up waits while a
// group restart is required.
func (a *apiHandlers) updatePD(w http.ResponseWriter, r *http.Request) {
	dep, placement, ok := a.pdDeployment(w, r)
	if !ok {
		return
	}
	var req pdUpdateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	// While the server refuses growth (ADR 0131 decision 3) more units, or
	// units with more cards, are refused; fewer and the fallback are served.
	if growth := platformGrowthRefusal(r.Context()); growth != nil && planning.PDUpdateGrows(placement.PD, req.Roles) {
		writeErr(w, http.StatusForbidden, growth)
		return
	}
	next, err := a.scaling().ApplyPDUpdate(dep, placement.PD, planning.PDUpdate{Mode: req.Mode, Roles: req.Roles, KVLoadFailure: req.KVLoadFailure, Fallback: req.Fallback})
	if err != nil {
		writePDUpdateErr(w, err)
		return
	}
	roles := make([]string, 0, len(req.Roles))
	for role := range req.Roles {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		if from, to := len(placement.PD.Units(role)), len(next.Units(role)); from != to {
			a.operatorEvent(r, dep, store.EventReplicasChanged, map[string]any{"role": role, "from": from, "to": to})
		}
	}
	updated, err := a.inTenant(r).Deployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, updated))
}

// writePDUpdateErr answers a PD update that was not written. The write
// happens only while the placement is still the one read and judged
// (store.SetDeploymentPlacement): another write in between is answered as
// the replica count's is, to be read again and retried; a deployment
// deleted in between is 404; anything else is the scaling's own answer.
func writePDUpdateErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrStateChanged):
		writeProductError(w, http.StatusConflict, ErrorReplicasChanged, "the replicas changed since the request was read; read them again", nil)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	default:
		writeScaleErr(w, err)
	}
}
