package api

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
)

// deleteSlurmCluster answers DELETE /slurm/clusters/{uuid}. An entry with
// nodes is kept (SLURM_CLUSTER_HAS_NODES) unless with_offline_nodes=true
// deletes it together with them, provided none is online, none has instances
// and no deployment names one (SLURM_CLUSTER_NODES_ONLINE,
// SLURM_CLUSTER_NODES_HAVE_INSTANCES, SLURM_CLUSTER_NODES_IN_USE); the
// entry's DTO says which beforehand (delete_with_nodes_blocker).
//
// The nodes go as the caller deletes them, so a refusal names only the
// deployments of the caller's tenant (ADR 0099 decision 7).
func (a *apiHandlers) deleteSlurmCluster(w http.ResponseWriter, r *http.Request) {
	withNodes := false
	if values, present := r.URL.Query()["with_offline_nodes"]; present {
		var err error
		if len(values) != 1 {
			slurmInvalid(w, "with_offline_nodes", "must be a single boolean")
			return
		}
		if withNodes, err = strconv.ParseBool(values[0]); err != nil {
			slurmInvalid(w, "with_offline_nodes", "must be a single boolean")
			return
		}
	}
	st := a.d.Store.SlurmClusterRepo().DeletingAs(requestDeleter(r))
	if err := a.slurm.DeleteEntry(st, a.d.Log, chi.URLParam(r, "uuid"), withNodes); err != nil {
		writeSlurmErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
