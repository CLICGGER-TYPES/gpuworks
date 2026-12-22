package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deploy"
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
	writeJSON(w, http.StatusCreated, a.deploymentDTO(created, true))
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
	writeJSON(w, http.StatusOK, a.deploymentDTOWithInstances(rows, dep, true, insts))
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
	writeJSON(w, http.StatusOK, a.deploymentDTO(dep, true))
}

func (a *apiHandlers) stopDeployment(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	// The deployment is read in the caller's tenant first: the write below
	// goes by id across tenants, so another tenant's deployment answers as a
	// missing one does (ADR 0099 decision 6).
	if _, err := a.inTenant(r).Deployment(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
		} else {
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	if err := a.d.Store.SetDeploymentState(id, store.DeployStopped); err != nil {
		switch {
		case errors.Is(err, store.ErrStateChanged):
			writeProductError(w, http.StatusConflict, ErrorDeploymentDeleting, "the deployment is being deleted", nil)
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, http.StatusNotFound, err)
		default:
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopping"})
}

func (a *apiHandlers) deleteDeployment(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	tenant := a.inTenant(r)
	dep, err := tenant.Deployment(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if r.URL.Query().Get("force") == "true" {
		// A force delete guarantees that the CONTROL-PLANE record goes away,
		// even when the node is unreachable. It must still give the node a
		// chance to tear the container down on the way out: sending nothing
		// left the container running with its GPU allocated and no deployment
		// left to explain it (measured at 37.4 GiB), and nothing would ever
		// reap it.
		//
		// The node is told by re-syncing its desired state, which is the
		// existing mechanism for this: agent-side SetDesiredFull walks the
		// instances it had and tears down every one that is no longer in the
		// desired set. That has to happen AFTER the row is gone, or the
		// re-sync would still be describing the deployment as live. It is
		// best-effort and not waited on - that is what force means - so an
		// unreachable node is logged and the delete proceeds regardless.
		nodeUUIDs := map[string]bool{}
		if insts, err := tenant.InstancesForDeployment(id); err == nil {
			for _, inst := range insts {
				if node, err := a.d.Store.NodeByID(inst.NodeID); err == nil && node.UUID != "" {
					nodeUUIDs[node.UUID] = true
				}
			}
		}
		if err := a.d.Store.DeleteDeploymentContext(r.Context(), id); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		for uuid := range nodeUUIDs {
			if err := a.d.NodeSync.SyncNodeContext(r.Context(), uuid); err != nil && a.d.Log != nil {
				a.d.Log.Warn("force delete: could not re-sync node to reap the container",
					"deployment", id, "node", uuid, "err", err)
			}
		}
		// Its managed directories go the way an ordinary delete's do (ADR 0077).
		if releaser, ok := a.d.NodeSync.(deploymentDirReleaser); ok && deploy.SnapshotDeclaresManagedDirs(dep.CatalogSelectionSnapshot) {
			releaser.ReleaseDeploymentDirsContext(r.Context(), id)
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	if dep.State != store.DeployDeleting {
		if err := a.d.Store.SetDeploymentStateContext(r.Context(), id, store.DeployDeleting); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusNotFound, err)
			} else {
				writeErr(w, http.StatusInternalServerError, err)
			}
			return
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "deleting"})
}

// evaluate previews the assembled vllm command line for the deploy form.
