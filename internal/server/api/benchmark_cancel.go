package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
)

// writeBenchmarkErr answers a benchmark use case's refusal with the status
// its Kind maps to.
func writeBenchmarkErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch benchexec.KindOf(err) {
	case benchexec.KindInvalid:
		status = http.StatusBadRequest
	case benchexec.KindConflict:
		status = http.StatusConflict
	case benchexec.KindNotFound:
		status = http.StatusNotFound
	case benchexec.KindUnauthenticated:
		status = http.StatusUnauthorized
	case benchexec.KindUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeErr(w, status, err)
}

// cancelBenchmark answers POST /benchmarks/{id}/cancel with the run as it is
// once canceled, or as it ended before (benchexec.Canceler).
func (a *apiHandlers) cancelBenchmark(w http.ResponseWriter, r *http.Request) {
	canceler := benchexec.NewCanceler(a.inTenant(r), a.d.Benchmarks.Executions, a.d.CallNode, a.d.NodeSync)
	run, err := canceler.Cancel(r.Context(), parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeBenchmarkErr(w, err)
		return
	}
	out, err := a.oneBenchmarkDTOContext(r.Context(), run, false)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, a.benchmarkAnswer(r, out))
}
