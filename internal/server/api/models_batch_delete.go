package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// batchDeleteModels answers POST /models/batch-delete: it deletes the models
// of the selection or the current page (ids), or of the current filter
// results (filter, evaluated again here with the list's own matcher and held
// to the expected_total the user confirmed), each as DELETE /models/{id}
// would, in one transaction. A model that is refused is reported with the
// code and params DELETE /models/{id} answers, and leaves the others deleted
// (docs/dev/batch-operations.md).
func (a *apiHandlers) batchDeleteModels(w http.ResponseWriter, r *http.Request) {
	var req dto.ModelBatchDeleteRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	var ids []uint
	switch {
	case req.Filter != nil && req.IDs != nil:
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "give ids or filter, not both", map[string]any{"field": "filter", "detail": "ids or filter"})
		return
	case req.Filter != nil:
		if req.ExpectedTotal == nil || *req.ExpectedTotal < 0 {
			writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "a filter needs the expected_total the user confirmed", map[string]any{"field": "expected_total", "detail": "required with filter"})
			return
		}
		if *req.ExpectedTotal > batchLimit {
			writeBatchTooLarge(w, batchLimit, *req.ExpectedTotal)
			return
		}
		matched, ok := a.modelsMatchingFilter(w, *req.Filter)
		if !ok || !batchFilterMatches(w, matched, *req.ExpectedTotal, batchLimit) {
			return
		}
		ids = matched
	case req.IDs != nil:
		if req.ExpectedTotal != nil {
			writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "expected_total goes with a filter", map[string]any{"field": "expected_total", "detail": "only with filter"})
			return
		}
		var ok bool
		if ids, ok = batchIDs(w, req.IDs, batchLimit); !ok {
			return
		}
	default:
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "give ids or filter", map[string]any{"field": "ids", "detail": "ids or filter"})
		return
	}
	by := requestDeleter(r)
	outcomes, err := a.d.Store.DeleteModels(ids, req.DeleteStoppedDeployments, by)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	result := dto.ModelBatchDeleteResult{Total: len(outcomes), Items: make([]dto.ModelBatchDeleteItem, len(outcomes))}
	for i, o := range outcomes {
		item := dto.ModelBatchDeleteItem{ID: o.ID, Name: o.Name}
		switch {
		case o.Err == nil:
			item.Status = dto.ModelBatchDeleted
			result.Deleted++
			// Like a refusal, the answer names only the caller's tenant's
			// deployments; a platform administrator's deletion may take
			// other tenants' with it, which are only counted.
			for _, dep := range o.Deployments {
				if dep.TenantID != by.Tenant {
					item.DeletedOtherTenants++
					continue
				}
				item.DeletedDeployments = append(item.DeletedDeployments, dto.ModelDeploymentRef{ID: dep.ID, Name: dep.Name})
			}
			a.releaseDeletedDeploymentDirs(r.Context(), o.Deployments)
		case errors.Is(o.Err, store.ErrNotFound):
			item.Status = dto.ModelBatchNotFound
			result.NotFound++
		default:
			// The code and params DELETE /models/{id} answers this model with.
			refusal := modelDeleteRefusalOf(r, o.Err)
			item.Status, item.ProductMessage = dto.ModelBatchFailed, &refusal.ProductMessage
			result.Failed++
		}
		result.Items[i] = item
	}
	a.logModelBatchDelete(r, req, result)
	writeJSON(w, http.StatusOK, result)
}

// modelsMatchingFilter is the ids of the models GET /models lists for filter,
// read the way the list reads them. A filter the list would refuse is
// answered with the list's refusal.
func (a *apiHandlers) modelsMatchingFilter(w http.ResponseWriter, f dto.ModelListFilter) ([]uint, bool) {
	values := url.Values{}
	if q := strings.TrimSpace(f.Q); q != "" {
		values.Set("q", q)
	}
	for name, list := range map[string][]string{"source": f.Source, "operation": f.Operation, "source_id": f.SourceID} {
		if len(list) > 0 {
			values.Set(name, strings.Join(list, ","))
		}
	}
	query, filter, _, err := parseModelListQuery(&http.Request{URL: &url.URL{RawQuery: values.Encode()}})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return nil, false
	}
	models, err := a.d.Store.ListModels()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return nil, false
	}
	var ids []uint
	for i := range models {
		if modelMatches(a.modelDTO(&models[i], false), query, filter) {
			ids = append(ids, models[i].ID)
		}
	}
	return ids, true
}

// logModelBatchDelete writes the batch's audit line: who asked, for which
// scope, and what became of each model. The access log has the request but
// not the per-model outcome.
func (a *apiHandlers) logModelBatchDelete(r *http.Request, req dto.ModelBatchDeleteRequest, result dto.ModelBatchDeleteResult) {
	if a.d.Log == nil {
		return
	}
	actor := ""
	if claims, ok := a.claimsFromRequest(r); ok {
		actor = claims.Username
	}
	attrs := []any{"actor", actor, "scope", "ids", "with_stopped_deployments", req.DeleteStoppedDeployments,
		"total", result.Total, "deleted", result.Deleted, "not_found", result.NotFound, "failed", result.Failed}
	if req.Filter != nil {
		attrs[3] = "filter"
		attrs = append(attrs, "filter", fmt.Sprintf("%+v", *req.Filter), "expected_total", *req.ExpectedTotal)
	}
	outcomes := make([]string, len(result.Items))
	for i, item := range result.Items {
		outcomes[i] = fmt.Sprintf("%d:%s", item.ID, item.Status)
		if item.ProductMessage != nil {
			outcomes[i] += ":" + item.Code
		}
	}
	a.d.Log.Info("model batch delete", append(attrs, "items", strings.Join(outcomes, ","))...)
}
