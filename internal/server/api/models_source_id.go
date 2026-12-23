package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
)

// updateModel changes the source id of a local or URL model (PATCH
// /models/{id}, deployment.ChangeModelSourceID).
func (a *apiHandlers) updateModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SourceID *string `json:"source_id"`
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 64 << 10, Invalid: func(w http.ResponseWriter, err error) {
		writeProductError(w, http.StatusBadRequest, ErrorModelSourceIDInvalid, "invalid model update JSON", map[string]any{"detail": err.Error()})
	}}) {
		return
	}
	model, err := deployment.ChangeModelSourceID(a.d.Store, parseUint(chi.URLParam(r, "id")), req.SourceID)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.modelDTO(model, true))
}
