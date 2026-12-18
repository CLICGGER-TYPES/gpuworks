package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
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
	unlock, ok := a.lockForSleepTerm(w, r)
	if !ok {
		return
	}
	defer unlock()
	level, mode, ok := sleepOrderParams(w, r)
	if !ok {
		return
	}
	dep, members, ok := a.instanceSleepTarget(w, r, true)
	if !ok {
		return
	}
	wakes, ok := wakeOnRequestParam(w, r, dep)
	if !ok {
		return
	}
	if a.refuseUnsupportedSleepTargets(w, dep.Engine, members) {
		return
	}
	// A replica sleeps whole or not at all: its members are one engine.
	if _, ok := a.orderSleep(w, dep, planning.SleepOrder{
		Pref: planning.SleepPreference(level), Mode: mode, Held: !wakes, Instances: uuidsOf(members), Whole: true,
		Record: func(planning.SleepOrdered) store.EventRecord {
			return a.sleepOrderedRecord(r, level, mode, "replica", "", uuidsOf(members), wakes)
		},
	}, writeReplicaOrderErr); !ok {
		return
	}
	writeJSON(w, http.StatusOK, dto.SleepOrder{Status: "sleeping", Level: level, Mode: mode, Instances: uuidsOf(members), WakeOnRequest: wakes})
}

// wakeInstance wakes the replica an instance fills once its GPUs can take it
// back, the same admission as for the deployment, for this replica alone.
func (a *apiHandlers) wakeInstance(w http.ResponseWriter, r *http.Request) {
	how, ok := wakeWaitParams(w, r)
	if !ok {
		return
	}
	if how.yield {
		unlock, ok := a.lockForSleepTerm(w, r)
		if !ok {
			return
		}
		defer unlock()
	} else {
		defer a.orders().Lock()()
	}
	dep, members, ok := a.instanceSleepTarget(w, r, false)
	if !ok {
		return
	}
	insts, err := a.inTenant(r).InstancesForDeployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	match, err := a.deploymentUnitMatch(dep, insts)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if how.wait || how.yield {
		a.wakeAndWait(w, r, dep, match, members, false, how)
		return
	}
	_, refused, err := planning.OrderWake(a.d.Store, dep, match, members, false, false, a.wakeOrdered(r))
	if writeTenantDisabled(w, err) {
		return
	}
	if err != nil {
		writeReplicaOrderErr(w, err)
		return
	}
	if len(refused) > 0 {
		writeWakeRefusal(w, refused)
		return
	}
	writeJSON(w, http.StatusOK, dto.WakeResult{Status: "waking", Instances: uuidsOf(members)})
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

// uuidsOf is the instances' UUIDs in sorted order, so responses list them
// deterministically.
func uuidsOf(insts []store.Instance) []string {
	out := make([]string, 0, len(insts))
	for _, in := range insts {
		out = append(out, in.UUID)
	}
	slices.Sort(out)
	return out
}

// wakeRefusalDTO is a refusal as the wire lists it. A GPU held outside the
// platform has no shortfall to add: how much it lacks is unknown.
func wakeRefusalDTO(r planning.WakeRefusal) dto.WakeRefusal {
	out := dto.WakeRefusal{Instances: uuidsOf(r.Instances), Node: nodeDisplayName(r.Node), GPUIndexes: []int{}, Occupants: []string{}}
	var shortfallBytes int64
	var others []uint
	for _, s := range r.Verdict.Shortfalls {
		out.GPUIndexes = append(out.GPUIndexes, s.GPUIndex)
		out.Occupants = appendUnique(out.Occupants, s.Occupants...)
		others = appendUniqueIDs(others, s.OtherTenantOccupants...)
		if s.HeldOutside {
			out.HeldOutside = true
			continue
		}
		shortfallBytes += s.NeedBytes - s.FreeBytes
	}
	out.ShortfallGiB = fmt.Sprintf("%.1f", float64(shortfallBytes)/(1<<30))
	out.OtherTenants = len(others)
	return out
}

// appendUniqueIDs appends the ids not yet in ids.
func appendUniqueIDs(ids []uint, more ...uint) []uint {
	for _, id := range more {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// writeWakeRefusal answers a wake the GPUs cannot take with 409: the message
// and params describe the first refusal, "refused" lists every one. A GPU a
// process outside the platform holds is its own code: freeing it is not a
// matter of stopping a deployment. held_by says what keeps the memory, so the
// message names only who can free it: awake occupants, other sleepers, or
// nobody (sleep.HeldBy). can_yield says whether yielding is offered: awake
// occupants are on a short card (sleep.CanYield), never for a card held
// outside the platform, which no yield frees. Whether they can sleep is
// decided when yielding (WAKE_YIELD_BLOCKED); the console's offer follows it.
//
// Cards are shared by every tenant, but the answer names only the deployments
// of the waking deployment's tenant (ADR 0099 decision 7): those of other
// tenants, awake or asleep on the cards, are counted in other_tenants (on
// the answer and on each shortfall), sent only when there are any, and still
// decide held_by and can_yield, since they keep the memory all the same.
func writeWakeRefusal(w http.ResponseWriter, refusals []planning.WakeRefusal) {
	first := wakeRefusalDTO(refusals[0])
	shortfalls := make([]map[string]any, 0, len(refusals[0].Verdict.Shortfalls))
	sleepers := []string{}
	var otherOccupants, otherSleepers []uint
	for _, s := range refusals[0].Verdict.Shortfalls {
		shortfall := map[string]any{
			"gpu_index": s.GPUIndex, "need_bytes": s.NeedBytes, "free_bytes": s.FreeBytes, "occupants": s.Occupants, "sleepers": s.Sleepers, "held_outside": s.HeldOutside,
		}
		if n := len(appendUniqueIDs(append([]uint{}, s.OtherTenantOccupants...), s.OtherTenantSleepers...)); n > 0 {
			shortfall["other_tenants"] = n
		}
		shortfalls = append(shortfalls, shortfall)
		otherOccupants = appendUniqueIDs(otherOccupants, s.OtherTenantOccupants...)
		if !s.HeldOutside {
			sleepers = appendUnique(sleepers, s.Sleepers...)
			otherSleepers = appendUniqueIDs(otherSleepers, s.OtherTenantSleepers...)
		}
	}
	others := len(appendUniqueIDs(append([]uint{}, otherOccupants...), otherSleepers...))
	heldBy := planning.WakeHeldBy(len(first.Occupants)+len(otherOccupants), len(sleepers)+len(otherSleepers))
	all := make([]dto.WakeRefusal, 0, len(refusals))
	for _, r := range refusals {
		all = append(all, wakeRefusalDTO(r))
	}
	params := map[string]any{
		"node": first.Node, "gpu_indexes": first.GPUIndexes, "shortfall_gib": first.ShortfallGiB,
		"occupants": first.Occupants, "sleepers": sleepers, "held_by": heldBy, "can_yield": !first.HeldOutside && planning.WakeCanYield(heldBy), "shortfalls": shortfalls, "refused": all,
	}
	if others > 0 {
		params["other_tenants"] = others
	}
	if first.HeldOutside {
		writeProductError(w, http.StatusConflict, ErrorWakeGPUHeldOutside,
			fmt.Sprintf("GPU %v on node %s is held by a process outside the platform; the sleeping instance stays asleep until it is gone", first.GPUIndexes, first.Node), params)
		return
	}
	short := fmt.Sprintf("GPU %v on node %s cannot take the sleeping instance back: %s GiB short", first.GPUIndexes, first.Node, first.ShortfallGiB)
	switch heldBy {
	case planning.WakeHeldByOccupants:
		if len(first.Occupants) > 0 {
			short += fmt.Sprintf("; stop or sleep %s first", strings.Join(first.Occupants, ", "))
		}
	case planning.WakeHeldBySleepers:
		if len(sleepers) > 0 {
			short += fmt.Sprintf("; the sleeping deployments %s keep part of its memory, stopping them frees it", strings.Join(sleepers, ", "))
		}
	}
	switch {
	case others == 1:
		short += "; a deployment of another tenant holds part of its memory"
	case others > 1:
		short += fmt.Sprintf("; %d deployments of other tenants hold part of its memory", others)
	}
	writeProductError(w, http.StatusConflict, ErrorWakeInsufficientGPUMemory, short, params)
}

// writeReplicaOrderErr answers an order that could not be written to a
// replica's instances. A member removed since the replica was read is the
// replicas changing under the request (409), not a server failure.
func writeReplicaOrderErr(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeProductError(w, http.StatusConflict, ErrorReplicasChanged, "the replica changed since the request was read; read it again", nil)
		return
	}
	writeErr(w, http.StatusInternalServerError, err)
}
