package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

func (a *apiHandlers) cloneInferenceTemplate(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SpecSource    string `json:"spec_source"`
		SpecName      string `json:"spec_name"`
		SourceModelID string `json:"source_model_id"`
		ModelID       string `json:"model_id"`
		DisplayTitle  string `json:"display_title"`
	}
	if !decodeJSONBody(w, r, &input) {
		return
	}
	created, err := a.callerTemplateLibrary(r, false).Clone(r.Context(), inferencecatalog.CloneRequest{
		SourceModelID: input.SourceModelID, SpecSource: input.SpecSource, SpecName: input.SpecName,
		ModelID: input.ModelID, DisplayTitle: input.DisplayTitle,
	})
	if err != nil {
		writeTemplateLibraryErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, inferenceTemplateView(*created))
}
