package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// updateSlurmCluster edits an entry's settings. Agents take the settings
// they apply to their placeholder jobs from the server on every report
// (slurmReportInterval), so an edit reaches the nodes by itself and nothing
// is re-run on the cluster; the answer names what changed.
func (a *apiHandlers) updateSlurmCluster(w http.ResponseWriter, r *http.Request) {
	// Unknown fields are refused: a server URL, account or directory sent here
	// would otherwise look accepted.
	var req dto.SlurmClusterUpdate
	if !decodeJSONBody(w, r, &req) {
		return
	}
	updated, changed, err := slurmcluster.Edit(a.d.Store.SlurmClusterRepo(), chi.URLParam(r, "uuid"), slurmcluster.Changes{
		Name: req.Name, AccountUser: req.AccountUser, SbatchArgs: req.SbatchArgs,
		IdleReturnSeconds: req.IdleReturnSeconds, PendingTimeoutSeconds: req.PendingTimeoutSeconds,
	})
	if err != nil {
		writeSlurmErr(w, err)
		return
	}
	if a.d.Log != nil && len(changed) > 0 {
		a.d.Log.Info("slurm cluster edited", "cluster", updated.Name, "changed", strings.Join(changed, ","))
	}
	view, err := a.slurmClusterView(r.Context(), store.SlurmClusterOf(updated), a.enrollmentOffered(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.SlurmClusterEdit{Cluster: view, Changed: changed})
}
