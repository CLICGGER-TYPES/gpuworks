package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *apiHandlers) deleteBenchmark(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	tenant := a.inTenant(r)
	run, err := tenant.GetBenchmarkRun(id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	points, err := tenant.ListBenchmarkPoints(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := tenant.DeleteBenchmarkRun(id); errors.Is(err, store.ErrBenchmarkActive) {
		writeErr(w, http.StatusConflict, err)
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	root := filepath.Clean(a.d.Benchmarks.ArtifactDir)
	if root != "." {
		benchexec.RemoveRunDetailStaging(root, id)
		for _, point := range points {
			// This member's copy, under the name the reference resolves to
			// (ADR 0118 decisions 13 and 14).
			if path, ok := benchexec.ResolveDetail(root, point.DetailPath, id, point.Seq); ok {
				_ = os.Remove(path)
			}
		}
	}
	if run.LoadOrigin != "server" && a.d.NodeSync != nil {
		_ = a.d.NodeSync.SyncNodeContext(r.Context(), run.LoadOrigin)
	}
	w.WriteHeader(http.StatusNoContent)
}
