package api

import (
	"io"
	"net/http"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// evaluateInferenceTemplates answers what POST /inference-templates/import
// would find in the same body (YAML or a .gpuworks-catalog.tar.gz package,
// ?overwrite as for import) without writing anything: not the store, not the
// package storage. It checks parsing, validation against the component models
// the server already has, conversion to rows and the rule that assets and
// documentation need a package; it does not look for a name collision with an
// existing user spec (the import answers that with 409) and does not fetch
// weight sizes. The answer is 200 whether or not the document is valid.
func (a *apiHandlers) evaluateInferenceTemplates(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	overwrite, _ := strconv.ParseBool(r.URL.Query().Get("overwrite"))
	result := dto.InferenceTemplateEvaluation{Errors: []messages.Issue{}, Warnings: []messages.Issue{}}
	found := a.callerTemplateLibrary(r, false).Evaluate(raw, overwrite)
	if found.Signed {
		a.requireCommunityPreview(w, r, raw)
		return
	}
	if len(found.Errors) > 0 {
		result.Errors = found.Errors
	}
	if len(found.Warnings) > 0 {
		result.Warnings = found.Warnings
	}
	result.Valid = len(result.Errors) == 0
	writeJSON(w, http.StatusOK, result)
}
