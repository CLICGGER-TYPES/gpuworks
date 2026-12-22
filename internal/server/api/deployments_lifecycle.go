package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// startDeployment answers POST /deployments/{id}/start with the deployment
// as it is once started (deployment.Starter).
func (a *apiHandlers) startDeployment(w http.ResponseWriter, r *http.Request) {
	started, err := deployment.NewStarter(a.inTenant(r), a.d.Store, a.deployments()).Start(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentDTO(started, true))
}

// restartRequest is POST /deployments/{id}/restart's optional body. The
// default strategy is rolling: replicas are replaced one at a time, each
// draining while its replacement starts. "all" stops every instance at once.
type restartRequest struct {
	Strategy string `json:"strategy,omitempty"`
}

const (
	restartRolling = "rolling"
	restartAll     = "all"
)

// restartDeployment restarts every replica of a deployment, whatever its
// shape (single-node replicas, multi-node replicas, PD roles), from the
// current network and image resolution; every replica gets a fresh retry
// budget, so failed attempts are retired either way.
func (a *apiHandlers) restartDeployment(w http.ResponseWriter, r *http.Request) {
	tenant := a.inTenant(r)
	dep, err := tenant.Deployment(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req restartRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Optional: true}) {
		return
	}
	strategy := req.Strategy
	if strategy == "" {
		strategy = restartRolling
	}
	if strategy != restartRolling && strategy != restartAll {
		writeProductError(w, http.StatusBadRequest, ErrorRestartStrategyInvalid, "strategy must be rolling or all", map[string]any{"strategy": req.Strategy})
		return
	}
	if dep.State != store.DeployActive {
		writeProductError(w, http.StatusConflict, ErrorDeploymentNotActive, "only an active deployment can be restarted", map[string]any{"state": string(dep.State)})
		return
	}
	if err := a.checkRestartStorage(tenant, dep); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	if strategy == restartRolling {
		replicas, err := a.rollingRestartReplicas(tenant, dep)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		err = a.d.Store.RequestRollingRestart(dep.ID, time.Now().UTC())
		if a.restartRefused(tenant, w, dep, err) {
			return
		}
		a.operatorEvent(r, dep, store.EventDeploymentRollingRestarted, map[string]any{"replicas": replicas})
	} else {
		restarted, err := a.d.Store.RestartDeploymentNow(dep.ID)
		if a.restartRefused(tenant, w, dep, err) {
			return
		}
		a.operatorEvent(r, dep, store.EventDeploymentRestarted, map[string]any{"instances": restarted})
	}
	updated, err := tenant.Deployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, a.deploymentDTO(updated, true))
}

// restartRefused writes the response for a restart the store refused and
// reports whether it did: the deployment stopped being active since it was
// read, or the write failed.
func (a *apiHandlers) restartRefused(tenant *store.TenantStore, w http.ResponseWriter, dep *store.Deployment, err error) bool {
	switch {
	case err == nil:
		return false
	case writeTenantDisabled(w, err):
	case errors.Is(err, store.ErrStateChanged):
		current := dep.State
		if fresh, getErr := tenant.Deployment(dep.ID); getErr == nil {
			current = fresh.State
		}
		writeProductError(w, http.StatusConflict, ErrorDeploymentNotActive, "only an active deployment can be restarted", map[string]any{"state": string(current)})
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
	return true
}

// checkRestartStorage refuses a restart that would take a serving deployment
// down for good: an instance keeps serving while the storage it read from is
// unreachable (its weights are in GPU memory), but a replacement on that node
// could not load them, and a single-GPU restart removes the old instance
// before the new one starts. Whether a replacement could is the rule its
// launch follows (store.ModelSourceOn): refused there means refused here.
func (a *apiHandlers) checkRestartStorage(tenant *store.TenantStore, dep *store.Deployment) error {
	if dep.ModelID == 0 {
		return nil
	}
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		return err
	}
	rules, err := a.d.Store.SourceRulesFor(dep)
	if err != nil {
		return err
	}
	checked := map[uint]bool{}
	for _, inst := range insts {
		if checked[inst.NodeID] {
			continue
		}
		checked[inst.NodeID] = true
		node, err := a.d.Store.NodeByID(inst.NodeID)
		if err != nil {
			continue
		}
		src, err := a.d.Store.ModelSourceOn(dep.ModelID, node, rules)
		if err != nil {
			return err
		}
		if src.Action != store.SourceRefused {
			continue
		}
		storage, why := src.Location.Storage.Name, src.Reason
		if state := src.Location.NodeState; state != nil {
			why = state.State
		}
		name := nodeDisplayName(node)
		return productError(ErrorStorageUnavailableOnNode,
			"the storage "+storage+" is not ready on "+name+" ("+why+"); a restarted instance could not load the model",
			map[string]any{"storage": storage, "node": name, "state": why})
	}
	return nil
}

// rollingRestartReplicas is how many replicas a rolling restart of dep
// replaces one at a time, the count its event records; dep is a deployment
// of tenant.
func (a *apiHandlers) rollingRestartReplicas(tenant *store.TenantStore, dep *store.Deployment) (int, error) {
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		return 0, err
	}
	match, err := a.deploymentUnitMatch(dep, insts)
	if err != nil {
		return 0, err
	}
	return len(match.Slots), nil
}
