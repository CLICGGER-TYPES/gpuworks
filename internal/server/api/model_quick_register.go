package api

import (
	"context"
	"log/slog"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/deployment"
)

// QuickRegisterRequest is the small, non-blocking registration contract used
// when a deployment starts from an inference-template weight source. Metadata
// is deliberately best-effort and refreshed asynchronously after the model
// identity has been persisted.
type QuickRegisterRequest struct {
	Source            string `json:"source"`
	SourceID          string `json:"source_id"`
	Revision          string `json:"revision"`
	Name              string `json:"name"`
	WeightBytes       *int64 `json:"weight_bytes"`
	Quantization      string `json:"quantization"`
	Architecture      string `json:"architecture"`
	ContextLength     int    `json:"context_length"`
	ArtifactSubfolder string `json:"artifact_subfolder"`
}

// quickRegisterModel persists a template weight source without waiting for a
// repository metadata request. This keeps the deploy form responsive even
// when the model registry is slow or temporarily unavailable
// (deployment.ModelRegistrar.Quick).
func (a *apiHandlers) quickRegisterModel(w http.ResponseWriter, r *http.Request) {
	var req QuickRegisterRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 2 << 20}) {
		return
	}
	model, created, err := a.modelRegistrar().Quick(deployment.QuickModel{
		Source: req.Source, SourceID: req.SourceID, Revision: req.Revision, ArtifactSubfolder: req.ArtifactSubfolder,
		Name: req.Name, WeightBytes: req.WeightBytes, Quantization: req.Quantization, Arch: req.Architecture,
		ContextLength: req.ContextLength,
	})
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	if !created {
		writeJSON(w, http.StatusOK, a.modelDTO(model, true))
		return
	}
	// The request context is cancelled as soon as the client receives the
	// response. Use a detached context so metadata refresh can finish safely.
	go a.refreshQuickRegisteredMetadata(model.ID)
	writeJSON(w, http.StatusCreated, a.modelDTO(model, true))
}

// refreshQuickRegisteredMetadata fills in the facts of a model a quick
// registration created (deployment.ModelRegistrar.FillFacts); a failure is
// only logged.
func (a *apiHandlers) refreshQuickRegisteredMetadata(modelID uint) {
	step, err := a.modelRegistrar().FillFacts(context.Background(), modelID)
	if err != nil && a.d.Log != nil {
		a.d.Log.Warn("quick model registration metadata refresh failed", slog.String("operation", step), slog.Uint64("model_id", uint64(modelID)), slog.Any("error", err))
	}
}
