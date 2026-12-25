package api

import (
	"context"
	"net/http"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// releaseDeletedDeploymentDirs releases the managed directories of
// deployments deleted together with a model (deployment.ReleaseManagedDirs).
func (a *apiHandlers) releaseDeletedDeploymentDirs(ctx context.Context, deleted []store.DeploymentReference) {
	deployment.ReleaseManagedDirs(ctx, a.d.NodeSync, deleted)
}

// singleBoolQuery reads an optional boolean query parameter given at most
// once; anything else is answered 400 FIELD_INVALID and ok is false.
func singleBoolQuery(w http.ResponseWriter, r *http.Request, name string) (value, ok bool) {
	values, present := r.URL.Query()[name]
	if !present {
		return false, true
	}
	var err error
	if len(values) != 1 {
		err = strconv.ErrSyntax
	} else {
		value, err = strconv.ParseBool(values[0])
	}
	if err != nil {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, name+" must be a boolean", map[string]any{"field": name, "detail": "boolean"})
		return false, false
	}
	return value, true
}
