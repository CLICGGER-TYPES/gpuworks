package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// refreshDeploymentImageSources answers POST
// /deployments/{id}/image-sources/refresh: the deployment pulls its image by
// its template spec's image sources as they are now (ADR 0038, 2026-12-09
// amendment). Nothing restarts; the next pull uses them. 409
// DEPLOYMENT_IMAGE_SOURCES_CURRENT when they are not out of date
// (image_sources_outdated is false), 400 DEPLOYMENT_EDIT_RISK_UNCONFIRMED when
// they bring a managed deployment a high risk not confirmed when it was
// deployed, 409 DEPLOYMENT_CHANGED when other writes
// kept changing the deployment's snapshot meanwhile. The request takes no
// body; one that names a key is refused by the request body rules before
// anything is read.
func (a *apiHandlers) refreshDeploymentImageSources(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Optional: true}) {
		return
	}
	// The store's use cases and the marketplace's local check of a managed
	// deployment's release: no agent session (ADR 0126 decision 3).
	deps := a.storeDeploymentDeps()
	deps.Marketplace = a.d.Outside.Marketplace
	refreshed, err := deployment.New(deps).RefreshImageSources(r.Context(), a.deploymentCaller(r), parseUint(chi.URLParam(r, "id")))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
		return
	case errors.Is(err, store.ErrStateChanged):
		// Written over by other writes twice in a row.
		writeProductError(w, http.StatusConflict, ErrorDeploymentChanged, "the deployment changed while its image sources were refreshed; reload it", nil)
		return
	}
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	// Not a placement outcome: the deployment's placement status keeps
	// reporting what it did.
	a.operatorEventOfKind(r, refreshed.Deployment, store.EventKindLifecycle, store.EventDeploymentImageSourcesRefreshed, map[string]any{
		"before": strings.Join(refreshed.Before, ", "), "after": strings.Join(refreshed.After, ", "),
	})
	writeJSON(w, http.StatusOK, a.deploymentAnswer(r, refreshed.Deployment))
}
