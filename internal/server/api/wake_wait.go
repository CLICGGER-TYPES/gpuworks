package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// wakeWaitHow is how a wake that does not fit proceeds: wait waits for room
// (the automation wakes the sleepers once their GPUs can take them back);
// yield first puts the awake occupants of those GPUs to sleep at yieldPref,
// then waits. An operator's yield_level=1 is the platform's choice
// (yieldpolicy.LevelAuto): an occupant whose host cannot hold its weights
// gives way at L2, which needs no host memory, rather than refusing the wake.
type wakeWaitHow struct {
	wait, yield bool
	yieldPref   string
}

// wakeWaitParams reads ?wait=, ?yield= and ?yield_level= (1 or 2, default 1),
// writing the response when they are invalid.
func wakeWaitParams(w http.ResponseWriter, r *http.Request) (wakeWaitHow, bool) {
	how := wakeWaitHow{yieldPref: yieldpolicy.LevelAuto}
	for name, into := range map[string]*bool{"wait": &how.wait, "yield": &how.yield} {
		raw := r.URL.Query().Get(name)
		if raw == "" {
			continue
		}
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return how, false
		}
		*into = parsed
	}
	switch raw := r.URL.Query().Get("yield_level"); raw {
	case "", "1":
	case "2":
		how.yieldPref = yieldpolicy.LevelL2
	default:
		writeProductError(w, http.StatusBadRequest, ErrorSleepInvalidLevel, "sleep level must be 1 or 2", map[string]any{"level": raw})
		return how, false
	}
	return how, true
}

// wakeAndWait wakes the named sleepers that fit now and leaves the rest
// waiting for room; with yield, it first puts the awake occupants of the GPUs
// they need to sleep. A yield whose occupants cannot all sleep changes
// nothing (409). The caller holds the lifecycle lock.
func (a *apiHandlers) wakeAndWait(w http.ResponseWriter, r *http.Request, dep *store.Deployment, match planning.UnitMatch, named []store.Instance, whole bool, how wakeWaitHow) {
	woken, refused, err := planning.OrderWake(a.d.Store, dep, match, named, true, whole, a.wakeOrdered(r))
	if writeTenantDisabled(w, err) {
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	result := dto.WakeWaitResult{Status: "waking", Woken: uuidsOf(woken), Waiting: []string{}, Yielded: []string{}, YieldedHeld: []string{}}
	if len(refused) == 0 {
		writeJSON(w, http.StatusOK, result)
		return
	}
	if how.yield {
		targets, blockers, err := planning.YieldTargets(a.d.Store, a.d.Orders.Sightings(), refused)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if len(blockers) > 0 {
			// Cards are shared by every tenant, but the refusal names only
			// the occupants of dep's tenant: another tenant's are counted
			// (ADR 0099 decision 7). A process outside the platform is no
			// tenant's and is named as before.
			names := make([]string, 0, len(blockers))
			var elsewhere []uint
			for _, b := range blockers {
				name := b.Deployment
				if name == "" {
					name = "process outside the platform"
				} else if !planning.SameTenant(b.Tenant, dep.TenantID) {
					// Names are unique only in a tenant: another
					// tenant's are counted by deployment.
					elsewhere = appendUniqueIDs(elsewhere, b.DeploymentID)
					continue
				}
				names = appendUnique(names, name)
			}
			params := map[string]any{"occupants": names, "woken": result.Woken}
			fallback := fmt.Sprintf("cannot make room: %s cannot be put to sleep", strings.Join(names, ", "))
			if len(elsewhere) > 0 {
				params["other_tenants"] = len(elsewhere)
				fallback += fmt.Sprintf(" (and %d deployments of other tenants)", len(elsewhere))
			}
			writeProductError(w, http.StatusConflict, messages.ErrorWakeYieldBlocked, fallback, params)
			return
		}
		if a.refuseYieldWhileWaking(w, dep, targets, result.Woken) {
			return
		}
		var elsewhere []uint
		for _, target := range targets {
			// An occupant that shares its cards by yield policy gives them
			// up as it would to the platform: a request wakes it again. One
			// that never yields stays asleep until someone wakes it.
			wakes := planning.OperatorSleepWakesOnRequest(target.Deployment)
			members := uuidsOf(target.Members)
			_, refusal, err := planning.OrderSleep(a.d.Store, target.Deployment, planning.SleepOrder{
				Pref: how.yieldPref, Mode: proto.SleepModeWait, Held: !wakes, Instances: members, Whole: true,
				Sightings: a.d.Orders.Sightings(),
				Record: func(o planning.SleepOrdered) store.EventRecord {
					return store.EventRecord{
						Kind: store.EventKindAutomation,
						Code: store.EventYieldedForWake,
						Params: map[string]any{
							"deployment": dep.Name, "for_deployment": dep.ID, "instances": members,
							"level": o.Level, "wake_on_request": wakes,
						},
					}
				},
			}, a.hostMemory)
			if err != nil {
				writeReplicaOrderErr(w, err)
				return
			}
			if refusal != nil {
				writeSleepRefusal(w, http.StatusConflict, refusal)
				return
			}
			if !planning.SameTenant(target.Deployment.TenantID, dep.TenantID) {
				elsewhere = appendUniqueIDs(elsewhere, target.Deployment.ID)
				continue
			}
			result.Yielded = appendUnique(result.Yielded, target.Deployment.Name)
			if !wakes {
				result.YieldedHeld = appendUnique(result.YieldedHeld, target.Deployment.Name)
			}
		}
		result.YieldedOtherTenants = len(elsewhere)
	}
	for _, r := range refused {
		result.Waiting = append(result.Waiting, uuidsOf(r.Instances)...)
	}
	if err := a.d.Store.MarkWakeWaiting(dep.ID, result.Waiting, time.Now().UTC()); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.d.Store.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindAutomation, automation.EventWakeWaiting, map[string]any{"trigger": automation.TriggerOperator, "instances": result.Waiting, "yielded": result.Yielded})
	result.Status = "waiting"
	writeJSON(w, http.StatusAccepted, result)
}

// refuseYieldWhileWaking answers 409 SLEEP_WAKE_IN_FLIGHT, putting no
// occupant to sleep, when one whose sleep the yield needs is still waking:
// its sleep would be refused (planning.OrderSleep), as the residency arbiter
// leaves such a holder until it serves. The operator tries again once it
// does; waited_sec is how long its wake has been in flight, limit_sec how
// long a wake has to land (planning.WakeLandingLimit: past it, it no longer
// holds the yield up). Occupants of
// another tenant are counted, not named (ADR 0099 decision 7). It writes the
// response when it refuses.
func (a *apiHandlers) refuseYieldWhileWaking(w http.ResponseWriter, dep *store.Deployment, targets []planning.YieldTarget, woken []string) bool {
	params := map[string]any{"woken": woken}
	var names []string
	var elsewhere []uint
	now := time.Now().UTC()
	for _, target := range targets {
		if !target.Waking {
			continue
		}
		insts, err := a.d.Store.InstancesForDeployment(target.Deployment.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return true
		}
		held, _, err := planning.WakesHeldBack(a.d.Store, a.d.Orders.Sightings(), target.Deployment.ID, insts, target.Members, now)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return true
		}
		if len(held) == 0 {
			continue
		}
		refusal := planning.WakeInFlightRefusal(held)
		params["limit_sec"] = refusal.Params["limit_sec"]
		if waited, ok := refusal.Params["waited_sec"].(int); ok {
			if have, seen := params["waited_sec"].(int); !seen || waited > have {
				params["waited_sec"] = waited
			}
		}
		if planning.SameTenant(target.Deployment.TenantID, dep.TenantID) {
			names = appendUnique(names, target.Deployment.Name)
		} else {
			elsewhere = appendUniqueIDs(elsewhere, target.Deployment.ID)
		}
	}
	if names == nil && elsewhere == nil {
		return false
	}
	params["occupants"] = append([]string{}, names...)
	if len(elsewhere) > 0 {
		params["other_tenants"] = len(elsewhere)
	}
	writeProductError(w, http.StatusConflict, messages.ErrorSleepWakeInFlight, messages.SleepRefusalFallback(messages.ErrorSleepWakeInFlight), params)
	return true
}
