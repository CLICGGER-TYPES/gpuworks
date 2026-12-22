package api

import (
	"errors"
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// inferenceTemplateSchema serves the editor dictionary for the flat YAML:
// autocomplete, hover documentation, and first-pass client validation. The
// authoritative validation stays in ParseYAML + ValidateFlatCatalog.
func (a *apiHandlers) inferenceTemplateSchema(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, inferencecatalog.JSONSchema())
}

// inferenceTemplateYAML answers GET /inference-templates/yaml?model_id=…
// [&spec_source=user|upstream[&spec_name=…]]: a detail preview requests a
// single spec. The editor omits spec_name to retain all editable specs. The
// server writes it from the catalog types the import endpoint decodes
// (inferencecatalog.EditableYAML), so saving it back unchanged is lossless.
// model_id is a query parameter because its slashes do not fit a path segment.
func (a *apiHandlers) inferenceTemplateYAML(w http.ResponseWriter, r *http.Request) {
	modelID := strings.TrimSpace(r.URL.Query().Get("model_id"))
	if modelID == "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorInferenceTemplateModelRequired, "model_id is required", nil)
		return
	}
	specSource := strings.TrimSpace(r.URL.Query().Get("spec_source"))
	if specSource != "" && specSource != "user" && specSource != "upstream" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorInferenceTemplateSpecSourceInvalid, "spec_source must be user or upstream", map[string]any{"spec_source": specSource})
		return
	}
	model, err := a.inTenant(r).VisibleInferenceModel(a.deploymentCaller(r).Account, modelID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	if specSource == "" && includesCommunity(model) {
		writeErr(w, http.StatusConflict, refusalManaged())
		return
	}
	if name := strings.TrimSpace(r.URL.Query().Get("spec_name")); name != "" {
		if status, err := selectPortableSpecs(model, specSource, name); err != nil {
			writeErr(w, status, err)
			return
		}
	}
	data, err := inferencecatalog.EditableYAML(*model, specSource)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// deleteInferenceTemplateSpec retires one user-authored spec. Imports are
// additive, so this is the removal path. Query parameters keep model_id's
// slashes out of the path segment: DELETE /inference-templates/spec?model_id=…&spec=…
func (a *apiHandlers) deleteInferenceTemplateSpec(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	modelID := strings.TrimSpace(query.Get("model_id"))
	specName := strings.TrimSpace(query.Get("spec"))
	if modelID == "" || specName == "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorInferenceSpecTargetRequired, "model_id and spec are required", nil)
		return
	}
	keep := query.Get("keep_template")
	if query.Has("keep_template") && (len(query["keep_template"]) != 1 || (keep != "true" && keep != "false")) {
		writeErr(w, http.StatusBadRequest, listFilterError("keep_template", keep))
		return
	}
	var modelDeleted bool
	err := a.updateCatalog(func(_ *catalogChange) error {
		var err error
		modelDeleted, err = a.inTenant(r).DeleteUserSpec(a.deploymentCaller(r).Account, modelID, specName, keep == "true")
		return err
	})
	a.finishInferenceTemplateDelete(w, r, modelDeleted, err)
}

func (a *apiHandlers) deleteInferenceTemplate(w http.ResponseWriter, r *http.Request) {
	modelID := strings.TrimSpace(r.URL.Query().Get("model_id"))
	if modelID == "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorInferenceTemplateModelRequired, "model_id is required", nil)
		return
	}
	err := a.updateCatalog(func(_ *catalogChange) error {
		return a.inTenant(r).DeleteUserTemplate(a.deploymentCaller(r).Account, modelID)
	})
	a.finishInferenceTemplateDelete(w, r, true, err)
}

func (a *apiHandlers) finishInferenceTemplateDelete(w http.ResponseWriter, r *http.Request, modelDeleted bool, err error) {
	if err != nil {
		switch {
		case errors.Is(err, store.ErrCommunityReadOnly):
			writeErr(w, http.StatusConflict, refusalManaged())
		case errors.Is(err, store.ErrStateChanged):
			writeProductError(w, http.StatusConflict, messages.ErrorStateChanged, "the selected plan is now the last plan in this template", nil)
		case writeInUse(w, r, err):
		case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInferenceSpecNotFound):
			writeErr(w, http.StatusNotFound, err)
		case errors.Is(err, store.ErrInferenceSpecInUse), errors.Is(err, store.ErrInferenceModelReferenced), errors.Is(err, store.ErrInferenceTemplateMixedSources):
			writeErr(w, http.StatusConflict, err)
		default:
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "model_deleted": modelDeleted})
}
