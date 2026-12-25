package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// getDeploymentExample answers GET /deployments/{id}/example: the request
// that calls the deployment, as curl and Python snippets
// (deployment.RequestExample). ?base_url= names the origin the snippets
// send to, the address the caller reaches the platform at. Only a row that
// is not there is a 404 or a model without operations; a read that fails is
// the server's error.
func (a *apiHandlers) getDeploymentExample(w http.ResponseWriter, r *http.Request) {
	dep, err := a.inTenant(r).Deployment(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	model, err := a.d.Store.GetModel(dep.ModelID)
	if errors.Is(err, store.ErrNotFound) {
		model = nil
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	example, err := deployment.RequestExample(a.d.Store, dep, model, r.URL.Query().Get("base_url"))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, example)
}
