package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
)

// deleteBenchmark answers DELETE /benchmarks/{id} (benchexec.Deleter).
func (a *apiHandlers) deleteBenchmark(w http.ResponseWriter, r *http.Request) {
	deleter := benchexec.NewDeleter(a.inTenant(r), a.d.Benchmarks.ArtifactDir, a.d.NodeSync)
	if err := deleter.Delete(r.Context(), parseUint(chi.URLParam(r, "id"))); err != nil {
		writeBenchmarkErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
