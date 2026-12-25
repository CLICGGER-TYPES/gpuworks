package deployment

import (
	"fmt"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// WakeWait is how a wake that does not fit proceeds: Wait waits for room (the
// automation wakes the sleepers once their GPUs can take them back); Yield
// first puts the awake occupants of those GPUs to sleep at YieldPref, then
// waits. An operator's level 1 is the platform's choice
// (yieldpolicy.LevelAuto): an occupant whose host cannot hold its weights
// gives way at L2, which needs no host memory, rather than refusing the wake.
type WakeWait struct {
	Wait, Yield bool
	YieldPref   string
}

func (how WakeWait) waits() bool { return how.Wait || how.Yield }

// WakeWaited is what a wake that waits or yields did. No list is nil.
type WakeWaited struct {
	// Woken are the sleepers that fit; Waiting the rest, which wait for
	// room, none when all fit.
	Woken, Waiting []string
	// Yielded names the deployments of the woken one's tenant put to sleep
	// for it, YieldedHeld those of them no request wakes again;
	// YieldedOtherTenants counts the other tenants'.
	Yielded, YieldedHeld []string
	YieldedOtherTenants  int
}

// wakeAndWait wakes the named sleepers that fit now and leaves the rest
// waiting for room; with a yield, it first puts the awake occupants of the
// GPUs they need to sleep. A yield whose occupants cannot all sleep puts none
// to sleep and is KindConflict.
func (t *OrderTurn) wakeAndWait(dep *store.Deployment, match planning.UnitMatch, named []store.Instance, whole bool, how WakeWait, actor string) (Woken, error) {
	woken, refused, err := planning.OrderWake(t.d.Store, dep, match, named, true, whole, WakeOrdered(actor))
	if err != nil {
		return Woken{}, wakeFailed(err, internal)
	}
	result := &WakeWaited{Woken: InstanceUUIDs(woken), Waiting: []string{}, Yielded: []string{}, YieldedHeld: []string{}}
	if len(refused) == 0 {
		return Woken{Waited: result}, nil
	}
	if how.Yield {
		if err := t.yieldTo(dep, refused, how.YieldPref, result); err != nil {
			return Woken{}, err
		}
	}
	for _, r := range refused {
		result.Waiting = append(result.Waiting, InstanceUUIDs(r.Instances)...)
	}
	if err := t.d.Store.MarkWakeWaiting(dep.ID, result.Waiting, time.Now().UTC()); err != nil {
		return Woken{}, internal(err)
	}
	t.d.Store.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindAutomation, automation.EventWakeWaiting,
		map[string]any{"trigger": automation.TriggerOperator, "instances": result.Waiting, "yielded": result.Yielded})
	return Woken{Waited: result}, nil
}

// yieldTo puts the awake occupants of the GPUs the refused wakes of dep need
// to sleep at pref and adds them to result.
func (t *OrderTurn) yieldTo(dep *store.Deployment, refused []planning.WakeRefusal, pref string, result *WakeWaited) error {
	targets, blockers, err := planning.YieldTargets(t.d.Store, t.d.Sightings, refused)
	if err != nil {
		return internal(err)
	}
	if len(blockers) > 0 {
		return yieldBlocked(dep, blockers, result.Woken)
	}
	if err := t.yieldWhileWaking(dep, targets, result.Woken); err != nil {
		return err
	}
	if _, blocked, refusal, err := planning.YieldForWake(t.d.Store, dep, targets, pref, t.d.Sightings, t.d.HostMemory); err != nil {
		return replicaOrderFailed(err)
	} else if refusal != nil {
		return yieldSleepRefusal(dep, targets[blocked].Deployment, refusal, result.Woken)
	}
	var elsewhere []uint
	for _, target := range targets {
		// An occupant that shares its cards by yield policy gives them
		// up as it would to the platform: a request wakes it again. One
		// that never yields stays asleep until someone wakes it.
		wakes := planning.OperatorSleepWakesOnRequest(target.Deployment)
		if !planning.SameTenant(target.Deployment.TenantID, dep.TenantID) {
			elsewhere = appendMissing(elsewhere, target.Deployment.ID)
			continue
		}
		result.Yielded = appendMissing(result.Yielded, target.Deployment.Name)
		if !wakes {
			result.YieldedHeld = appendMissing(result.YieldedHeld, target.Deployment.Name)
		}
	}
	result.YieldedOtherTenants = len(elsewhere)
	return nil
}

// A card can be held by another tenant. Its runner image belongs to that
// tenant, so a refusal from that holder is reported as an anonymous blocker.
func yieldSleepRefusal(waking, holding *store.Deployment, refusal *planning.SleepRefusal, woken []string) error {
	if refusal.Code == messages.ErrorSleepL2ImageUnsupported {
		if !planning.SameTenant(waking.TenantID, holding.TenantID) {
			return conflict(productError(messages.ErrorWakeYieldBlocked,
				"cannot make room: an occupant of another tenant cannot sleep at the requested level",
				map[string]any{"occupants": []string{}, "other_tenants": 1, "woken": woken}))
		}
		refusal.Params["woken"] = woken
	}
	return conflict(sleepRefusalError(refusal))
}

// yieldBlocked refuses a yield to dep that blockers cannot sleep for.
//
// Cards are shared by every tenant, but the refusal names only the occupants
// of dep's tenant: another tenant's are counted (ADR 0099 decision 7). A
// process outside the platform is no tenant's and is named.
func yieldBlocked(dep *store.Deployment, blockers []planning.YieldBlocker, woken []string) error {
	names := make([]string, 0, len(blockers))
	var elsewhere []uint
	for _, b := range blockers {
		name := b.Deployment
		if name == "" {
			name = "process outside the platform"
		} else if !planning.SameTenant(b.Tenant, dep.TenantID) {
			// Names are unique only in a tenant: another tenant's are
			// counted by deployment.
			elsewhere = appendMissing(elsewhere, b.DeploymentID)
			continue
		}
		names = appendMissing(names, name)
	}
	params := map[string]any{"occupants": names, "woken": woken}
	fallback := fmt.Sprintf("cannot make room: %s cannot be put to sleep", strings.Join(names, ", "))
	if len(elsewhere) > 0 {
		params["other_tenants"] = len(elsewhere)
		fallback += fmt.Sprintf(" (and %d deployments of other tenants)", len(elsewhere))
	}
	return conflict(productError(messages.ErrorWakeYieldBlocked, fallback, params))
}

// yieldWhileWaking refuses a yield to dep with SLEEP_WAKE_IN_FLIGHT, putting
// no occupant to sleep, when one whose sleep the yield needs is still waking:
// its sleep would be refused (planning.OrderSleep), as the residency arbiter
// leaves such a holder until it serves. The operator tries again once it
// does; waited_sec is how long its wake has been in flight, limit_sec how
// long a wake has to land (planning.WakeLandingLimit: past it, it no longer
// holds the yield up). Occupants of another tenant are counted, not named
// (ADR 0099 decision 7).
func (t *OrderTurn) yieldWhileWaking(dep *store.Deployment, targets []planning.YieldTarget, woken []string) error {
	params := map[string]any{"woken": woken}
	var names []string
	var elsewhere []uint
	now := time.Now().UTC()
	for _, target := range targets {
		if !target.Waking {
			continue
		}
		insts, err := t.d.Store.InstancesForDeployment(target.Deployment.ID)
		if err != nil {
			return internal(err)
		}
		held, _, err := planning.WakesHeldBack(t.d.Store, t.d.Sightings, target.Deployment.ID, insts, target.Members, now)
		if err != nil {
			return internal(err)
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
			names = appendMissing(names, target.Deployment.Name)
		} else {
			elsewhere = appendMissing(elsewhere, target.Deployment.ID)
		}
	}
	if names == nil && elsewhere == nil {
		return nil
	}
	params["occupants"] = append([]string{}, names...)
	if len(elsewhere) > 0 {
		params["other_tenants"] = len(elsewhere)
	}
	return conflict(sleepRefusalError(&planning.SleepRefusal{Code: messages.ErrorSleepWakeInFlight, Params: params}))
}
