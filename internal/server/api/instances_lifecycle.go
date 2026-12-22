package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// restartInstance replaces the generation of the replica an instance fills.
// A follower names its whole generation: a collective cannot replace one
// process. By default the leader drains (the gateway sends it nothing new and
// it is retired once idle) while the controller starts the replacement;
// ?drain=false removes it at once. Either way it costs the replica no retry.
func (a *apiHandlers) restartInstance(w http.ResponseWriter, r *http.Request) {
	tenant := a.inTenant(r)
	uuid := chi.URLParam(r, "uuid")
	drain := true
	if raw := r.URL.Query().Get("drain"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		drain = parsed
	}
	inst, err := tenant.InstanceByUUID(uuid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	dep, err := tenant.Deployment(inst.DeploymentID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if dep.State != store.DeployActive {
		writeProductError(w, http.StatusConflict, ErrorDeploymentNotActive, "only an active deployment's instances can be restarted", map[string]any{"state": string(dep.State)})
		return
	}
	if err := deployment.CheckRestartStorage(tenant, a.d.Store, dep); err != nil {
		writeUseCaseErr(w, err)
		return
	}
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	match, err := a.deploymentUnitMatch(dep, insts)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	slot := match.SlotOf(uuid)
	if slot == nil {
		writeProductError(w, http.StatusConflict, ErrorInstanceNotServing, "the instance fills no replica: it failed, is draining or is being removed", map[string]any{"state": inst.State})
		return
	}
	leader := slot.Inst
	// Without draining the whole generation goes now; the followers would be
	// removed as orphans once the leader is gone anyway.
	to, uuids := proto.InstDraining, []string{leader.UUID}
	if !drain {
		to = proto.InstRemoving
		for _, follower := range slot.Followers {
			if follower != nil {
				uuids = append(uuids, follower.UUID)
			}
		}
	}
	err = a.d.Store.RestartReplica(dep.ID, uuids, to)
	if writeTenantDisabled(w, err) {
		return
	}
	if errors.Is(err, store.ErrStateChanged) {
		// The state that refused the write, not the one read before it.
		state := inst.State
		if current, readErr := tenant.InstanceByUUID(inst.UUID); readErr == nil {
			state = current.State
		}
		writeProductError(w, http.StatusConflict, ErrorInstanceNotServing, "the instance fills no replica: it failed, is draining or is being removed", map[string]any{"state": state})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.operatorEvent(r, dep, store.EventReplicaRestarted, map[string]any{"instance": leader.UUID, "drain": drain})
	updated, err := tenant.Deployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, a.deploymentAnswer(r, updated))
}
