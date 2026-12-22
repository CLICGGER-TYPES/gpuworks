package api

import (
	"context"
	"net/http"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// releaseDeletedDeploymentDirs releases the managed directories of
// deployments deleted together with what they referenced, the way a force
// delete's go: they ran nothing, so only those directories are left
// (ADR 0077).
func (a *apiHandlers) releaseDeletedDeploymentDirs(ctx context.Context, deleted []store.DeploymentReference) {
	releaser, ok := a.d.NodeSync.(deployment.ManagedDirReleaser)
	if !ok {
		return
	}
	for _, dep := range deleted {
		if deploy.SnapshotDeclaresManagedDirs(dep.CatalogSelectionSnapshot) {
			releaser.ReleaseDeploymentDirsContext(ctx, dep.ID)
		}
	}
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
