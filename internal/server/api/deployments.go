package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ---- deployments ----

// cloneDeployment copies a deployment (deployment.Service.Clone).
func (a *apiHandlers) cloneDeployment(w http.ResponseWriter, r *http.Request) {
	cloning, err := a.storeDeployments().Clone(a.deploymentCaller(r), parseUint(chi.URLParam(r, "id")))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var override struct {
		Name string `json:"name"`
	}
	if !decodeJSONBodyAs(w, r, &override, jsonBody{Optional: true}) {
		return
	}
	created, err := cloning.Create(override.Name)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, a.deploymentAnswer(r, created))
}

func (a *apiHandlers) getDeployment(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	tenant := a.inTenant(r)
	dep, err := tenant.Deployment(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	rows, err := deployment.NewStoreRowsWithConnections(a.d.Store, a.d.Preparation, a.d.Online).WithImageTransfers(dep, len(insts))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := a.deploymentDTOWithInstances(rows, dep, true, insts)
	if !a.readsLaunchSecrets(r) {
		maskDeployment(&out, dep)
	}
	writeJSON(w, http.StatusOK, out)
}

// settingsOf finds the deployment whose setting the request changes
// (deployment.SettingChanges); when there is none it answers the request
// and returns false, before the body is read.
func (a *apiHandlers) settingsOf(w http.ResponseWriter, r *http.Request) (*deployment.Settings, bool) {
	settings, err := deployment.NewSettingChanges(a.inTenant(r), a.d.Store).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return nil, false
	}
	return settings, true
}

// setRoutingPolicy answers PUT /deployments/{id}/routing
// (deployment.Settings.SetRoutingPolicy).
func (a *apiHandlers) setRoutingPolicy(w http.ResponseWriter, r *http.Request) {
	settings, ok := a.settingsOf(w, r)
	if !ok {
		return
	}
	var body struct {
		RoutingPolicy string `json:"routing_policy"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	dep, err := settings.SetRoutingPolicy(body.RoutingPolicy)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, dep))
}

// stopDeployment answers POST /deployments/{id}/stop (deployment.Stopper).
// The use case needs the store alone, so it is built apart from
// a.deployments, which reaches the agent sessions (ADR 0126 decision 3).
func (a *apiHandlers) stopDeployment(w http.ResponseWriter, r *http.Request) {
	if err := deployment.NewStopper(a.inTenant(r), a.d.Store).Stop(parseUint(chi.URLParam(r, "id"))); err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopping"})
}

// deleteDeployment answers DELETE /deployments/{id} (deployment.Deleter):
// accepted for the controller to carry out, or with ?force=true done at once.
func (a *apiHandlers) deleteDeployment(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	deleter := deployment.NewDeleter(a.inTenant(r), a.d.Store, a.d.NodeSync, a.d.Log)
	if r.URL.Query().Get("force") == "true" {
		if err := deleter.ForceDelete(r.Context(), id); err != nil {
			writeUseCaseErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	if err := deleter.Delete(r.Context(), id); err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "deleting"})
}

// evaluate previews the assembled vllm command line for the deploy form.
