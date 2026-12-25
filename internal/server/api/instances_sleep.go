package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Sleep and wake for one replica. The order names any instance of the
// replica; the intent is written on all of the replica's instances
// (planning.ReplicaMembers, store.OrderInstancesSleep), and the deployment's
// other replicas keep serving. Whether the replica may take the order is
// planning.InstanceSleepRefusal.

// sleepInstance orders the replica an instance fills to sleep (?level=1|2,
// ?mode=wait|abort, ?wake_on_request=true|false, as for the deployment).
func (a *apiHandlers) sleepInstance(w http.ResponseWriter, r *http.Request) {
	turn, err := a.sleepOrders(r, nil).LockForTerm(r.Context())
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	defer turn.Unlock()
	level, mode, ok := sleepOrderParams(w, r)
	if !ok {
		return
	}
	dep, members, ok := a.instanceSleepTarget(w, r, true)
	if !ok {
		return
	}
	wakes, ok := wakeOnRequestParam(w, r)
	if !ok {
		return
	}
	want := deployment.SleepWanted{Level: level, Mode: mode, WakeOnRequest: wakes}
	slept, err := turn.SleepReplica(dep, members, want, a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sleepOrderDTO(slept, want))
}

// wakeInstance wakes the replica an instance fills once its GPUs can take it
// back, the same admission as for the deployment, for this replica alone.
func (a *apiHandlers) wakeInstance(w http.ResponseWriter, r *http.Request) {
	how, ok := wakeWaitParams(w, r)
	if !ok {
		return
	}
	turn, err := a.sleepOrders(r, a.deploymentUnitMatch).LockForWake(r.Context(), how)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	defer turn.Unlock()
	dep, members, ok := a.instanceSleepTarget(w, r, false)
	if !ok {
		return
	}
	woken, err := turn.WakeReplica(dep, members, how, a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	if woken.Waited != nil {
		writeWakeWaited(w, woken.Waited)
		return
	}
	writeJSON(w, http.StatusOK, dto.WakeResult{Status: "waking", Instances: woken.Instances})
}

// instanceSleepTarget loads the instance a sleep (sleeping) or wake order
// names, its deployment and the instances of the replica it fills, and refuses
// what planning.InstanceSleepRefusal refuses: a deployment that cannot sleep
// (400), an instance that fills no replica or the last awake replica of a role
// the mode needs (409, the deployment's state). It writes the response on
// refusal.
func (a *apiHandlers) instanceSleepTarget(w http.ResponseWriter, r *http.Request, sleeping bool) (*store.Deployment, []store.Instance, bool) {
	tenant := a.inTenant(r)
	inst, err := tenant.InstanceByUUID(chi.URLParam(r, "uuid"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return nil, nil, false
	}
	dep, err := tenant.Deployment(inst.DeploymentID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return nil, nil, false
	}
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return nil, nil, false
	}
	match, err := a.deploymentUnitMatch(dep, insts)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return nil, nil, false
	}
	if refusal := planning.InstanceSleepRefusal(dep, match, inst, sleeping); refusal != nil {
		status := http.StatusBadRequest
		if refusal.Code == ErrorInstanceNotServing || refusal.Code == ErrorSleepRoleCannotEmpty {
			status = http.StatusConflict
		}
		writeSleepRefusal(w, status, refusal)
		return nil, nil, false
	}
	return dep, planning.ReplicaMembers(match.SlotOf(inst.UUID)), true
}

// writeSleepRefusal answers a refused sleep or wake order with its code and
// the English fallback; the UI renders the code.
func writeSleepRefusal(w http.ResponseWriter, status int, refusal *planning.SleepRefusal) {
	writeProductError(w, status, refusal.Code, messages.SleepRefusalFallback(refusal.Code), refusal.Params)
}
