// deployments_sleep.go carries the sleep and wake orders for a deployment.
// Lifecycle and wake admission live in internal/server/sleep and planning;
// selected-card sleep capability policy lives in planning. These handlers
// translate verdicts into HTTP and issue the resulting store orders.

package api

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// sleepDeployment sets the desired sleep level (?level=1|2, default 1) and the
// pause mode (?mode=wait|abort, default wait). The level and mode are stamped
// into each live instance's desired state, which the controller pushes to the
// agent. ?role= orders only a PD deployment's instances of that role; the
// deployment as a whole is then not under the order. ?wake_on_request= says
// whether a request wakes what the order puts to sleep, by default
// planning.OperatorSleepWakesOnRequest; a sleep a request wakes names the
// awake replicas rather than putting the deployment as a whole under the
// order, which only a held sleep does.
func (a *apiHandlers) sleepDeployment(w http.ResponseWriter, r *http.Request) {
	tenant := a.inTenant(r)
	unlock, ok := a.lockForSleepTerm(w, r)
	if !ok {
		return
	}
	defer unlock()
	level, mode, ok := sleepOrderParams(w, r)
	if !ok {
		return
	}
	dep, ok := a.sleepEligibleDeployment(w, r)
	if !ok {
		return
	}
	wakes, ok := wakeOnRequestParam(w, r, dep)
	if !ok {
		return
	}
	role := r.URL.Query().Get("role")
	if role == "" {
		insts, err := tenant.InstancesForDeployment(dep.ID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if a.refuseUnsupportedSleepTargets(w, dep.Engine, insts) {
			return
		}
		ordered, ok := a.orderSleep(w, dep, planning.SleepOrder{
			Pref: planning.SleepPreference(level), Mode: mode, Held: !wakes,
			Record: func(o planning.SleepOrdered) store.EventRecord {
				return a.sleepOrderedRecord(r, level, mode, "deployment", "", o.Instances, wakes)
			},
		}, writeErr500)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, sleepOrderDTO(ordered, level, mode, "", nil, wakes))
		return
	}
	named, ok := a.roleSleepTargets(tenant, w, dep, role, true)
	if !ok {
		return
	}
	if a.refuseUnsupportedSleepTargets(w, dep.Engine, named) {
		return
	}
	ordered, ok := a.orderSleep(w, dep, planning.SleepOrder{
		Pref: planning.SleepPreference(level), Mode: mode, Held: !wakes, Instances: uuidsOf(named),
		Record: func(o planning.SleepOrdered) store.EventRecord {
			slept := uuidsOf(named)
			if len(o.HeldBack) > 0 {
				slept = o.Instances
			}
			return a.sleepOrderedRecord(r, level, mode, "role", role, slept, wakes)
		},
	}, writeErr500)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, sleepOrderDTO(ordered, level, mode, role, uuidsOf(named), wakes))
}

// wakeOnRequestParam reads ?wake_on_request=true|false, whether a request
// wakes what an operator's sleep puts to sleep; absent, it is the
// deployment's default (planning.OperatorSleepWakesOnRequest). A deployment
// that cannot sleep was refused before. It writes the response when invalid.
func wakeOnRequestParam(w http.ResponseWriter, r *http.Request, dep *store.Deployment) (bool, bool) {
	raw := r.URL.Query().Get("wake_on_request")
	if raw == "" {
		return planning.OperatorSleepWakesOnRequest(dep), true
	}
	wakes, err := strconv.ParseBool(raw)
	if err != nil {
		writeProductError(w, http.StatusBadRequest, ErrorSleepInvalidWakeOnRequest, "wake_on_request must be true or false", map[string]any{"wake_on_request": raw})
		return false, false
	}
	return wakes, true
}

// sleepTermReadyWait bounds how long an API sleep or yielding-wake request
// waits for a newly elected leader's controller term to start and clear wake
// sightings (GWKS-1097). Overridable in tests.
var sleepTermReadyWait = 5 * time.Second

const sleepTermRetryAfter = time.Second

// lockForSleepTerm acquires the order lock only once the current leadership
// term has reset wake sightings (lifecycle.Orders.LockForTerm). Single-node
// servers acquire the lock immediately; on a cluster member whose new term has
// not started within sleepTermReadyWait, nothing is written and it answers a
// retryable 503 SLEEP_TERM_NOT_READY.
func (a *apiHandlers) lockForSleepTerm(w http.ResponseWriter, r *http.Request) (func(), bool) {
	waitCtx, cancel := context.WithTimeout(r.Context(), sleepTermReadyWait)
	defer cancel()
	unlock, err := a.orders().LockForTerm(waitCtx)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable,
			messages.Retryable(messages.ErrorSleepTermNotReady, sleepTermRetryAfter, nil,
				messages.SleepRefusalFallback(messages.ErrorSleepTermNotReady)).
				Because("controller_term_starting").Wrapping(err))
		return nil, false
	}
	return unlock, true
}

// orderSleep writes an operator's sleep order (planning.OrderSleep), which
// names its level explicitly: a refusal is 409 (the deployment's sleep
// eligibility was checked before, as a 400), a store failure goes to
// storeErr. It writes the response unless the order was written, and
// returns what was written.
func (a *apiHandlers) orderSleep(w http.ResponseWriter, dep *store.Deployment, order planning.SleepOrder, storeErr func(http.ResponseWriter, error)) (planning.SleepOrdered, bool) {
	order.Sightings = a.d.Orders.Sightings()
	ordered, refusal, err := planning.OrderSleep(a.d.Store, dep, order, a.hostMemory)
	if err != nil {
		storeErr(w, err)
		return planning.SleepOrdered{}, false
	}
	if refusal != nil {
		writeSleepRefusal(w, http.StatusConflict, refusal)
		return planning.SleepOrdered{}, false
	}
	return ordered, true
}

// sleepOrderDTO is the answer to a sleep order written: instances names
// what it was for; an order that held instances back lists them with their
// code and params, and the instances it put to sleep.
func sleepOrderDTO(ordered planning.SleepOrdered, level int, mode, role string, instances []string, wakes bool) dto.SleepOrder {
	out := dto.SleepOrder{Status: "sleeping", Level: level, Mode: mode, Role: role, Instances: instances, WakeOnRequest: wakes}
	if len(ordered.HeldBack) == 0 {
		return out
	}
	out.Instances = ordered.Instances
	for _, h := range ordered.HeldBack {
		out.HeldBack = append(out.HeldBack, dto.SleepHeldBack{Instance: h.Instance, ProductMessage: dto.ProductMessage{
			Code: h.Refusal.Code, Params: h.Refusal.Params, Message: messages.SleepRefusalFallback(h.Refusal.Code),
		}})
	}
	return out
}

func writeErr500(w http.ResponseWriter, err error) { writeErr(w, http.StatusInternalServerError, err) }

// sleepOrderParams reads ?level= and ?mode=, writing the response when they
// are invalid.
func sleepOrderParams(w http.ResponseWriter, r *http.Request) (int, string, bool) {
	level, mode, code := parseSleepOrder(r.URL.Query().Get("level"), r.URL.Query().Get("mode"))
	switch code {
	case ErrorSleepInvalidLevel:
		writeProductError(w, http.StatusBadRequest, code, "sleep level must be 1 or 2", map[string]any{"level": r.URL.Query().Get("level")})
		return 0, "", false
	case ErrorSleepInvalidMode:
		writeProductError(w, http.StatusBadRequest, code, "sleep mode must be wait or abort", map[string]any{"mode": r.URL.Query().Get("mode")})
		return 0, "", false
	}
	return level, mode, true
}

// parseSleepOrder validates protocol values at the HTTP boundary. Sleep levels
// and pause modes are shared wire vocabulary, so their values live in proto;
// this package owns the API error codes and fallback text.
func parseSleepOrder(rawLevel, rawMode string) (level int, mode string, code string) {
	switch rawLevel {
	case "", "1":
		level = proto.SleepLevelL1
	case "2":
		level = proto.SleepLevelL2
	default:
		return 0, "", ErrorSleepInvalidLevel
	}
	switch rawMode {
	case "":
		mode = proto.SleepModeWait
	case proto.SleepModeWait, proto.SleepModeAbort:
		mode = rawMode
	default:
		return 0, "", ErrorSleepInvalidMode
	}
	return level, mode, ""
}

// wakeDeployment wakes a sleeping deployment once its GPUs can take the
// instances back. A card an awake co-tenant has since claimed refuses the wake
// with the shortfall, rather than letting the engine find out by running out of
// memory. ?role= wakes only a PD deployment's instances of that role.
// ?partial=true wakes the sleepers that fit and lists the rest with their
// shortfall instead of refusing them all. Any wake withdraws a deployment-wide
// sleep order.
func (a *apiHandlers) wakeDeployment(w http.ResponseWriter, r *http.Request) {
	tenant := a.inTenant(r)
	partial := false
	if raw := r.URL.Query().Get("partial"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		partial = parsed
	}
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
	dep, ok := a.sleepEligibleDeployment(w, r)
	if !ok {
		return
	}
	role := r.URL.Query().Get("role")
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	named := planning.Sleepers(insts)
	if role != "" {
		if named, ok = a.roleSleepTargets(tenant, w, dep, role, false); !ok {
			return
		}
	}
	match, err := a.deploymentUnitMatch(dep, insts)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if how.wait || how.yield {
		a.wakeAndWait(w, r, dep, match, named, role == "", how)
		return
	}
	woken, refused, err := planning.OrderWake(a.d.Store, dep, match, named, partial, role == "", a.wakeOrdered(r))
	if writeTenantDisabled(w, err) {
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if len(woken) == 0 && len(refused) > 0 {
		writeWakeRefusal(w, refused)
		return
	}
	result := dto.WakeResult{Status: "waking"}
	if partial {
		result.Woken = uuidsOf(woken)
		for _, refusal := range refused {
			result.Refused = append(result.Refused, wakeRefusalDTO(refusal))
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// refuseUnsupportedSleepTargets translates the shared planning decision to
// HTTP. New sleep commands use this check; wake admission deliberately does not.
func (a *apiHandlers) refuseUnsupportedSleepTargets(w http.ResponseWriter, engine string, insts []store.Instance) bool {
	refusal, err := planning.UnsupportedSleepTarget(engine, insts, a.d.Store)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return true
	}
	if refusal == nil {
		return false
	}
	writeSleepRefusal(w, http.StatusBadRequest, refusal)
	return true
}

// sleepEligibleDeployment loads the deployment a sleep or wake order names and
// refuses the order when the deployment cannot sleep at all. It writes the
// response on refusal.
func (a *apiHandlers) sleepEligibleDeployment(w http.ResponseWriter, r *http.Request) (*store.Deployment, bool) {
	dep, err := a.inTenant(r).Deployment(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return nil, false
	}
	if code := planning.SleepEligibility(dep); code != "" {
		writeSleepRefusal(w, http.StatusBadRequest, &planning.SleepRefusal{Code: code, Params: map[string]any{"engine": dep.Engine}})
		return nil, false
	}
	return dep, true
}

// roleSleepTargets is a PD deployment's instances of a role that a sleep
// (sleeping) or wake order by role names, refused as planning.RoleSleepRefusal
// says. It writes the response on refusal.
func (a *apiHandlers) roleSleepTargets(tenant *store.TenantStore, w http.ResponseWriter, dep *store.Deployment, role string, sleeping bool) ([]store.Instance, bool) {
	if refusal := planning.RoleSleepRefusal(dep, role, sleeping); refusal != nil {
		writeSleepRefusal(w, http.StatusBadRequest, refusal)
		return nil, false
	}
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return nil, false
	}
	return planning.RoleInstances(insts, role), true
}

// writeSleepRefusal answers a refused sleep or wake order with its code and
// the English fallback; the UI renders the code.
func writeSleepRefusal(w http.ResponseWriter, status int, refusal *planning.SleepRefusal) {
	writeProductError(w, status, refusal.Code, messages.SleepRefusalFallback(refusal.Code), refusal.Params)
}

func appendUnique(values []string, more ...string) []string {
	for _, v := range more {
		if !slices.Contains(values, v) {
			values = append(values, v)
		}
	}
	return values
}

// hostMemory is a node's host memory as its agent recently reported it, read
// from the metrics store's newest samples (Deps.MetricsLatest) by
// planning.RecentHostMemory, the one reader of host memory for an operator's
// L1 sleep and the automation's.
func (a *apiHandlers) hostMemory(nodeUUID string) (available, total int64, ok bool) {
	latest := a.d.MetricsLatest
	if latest == nil {
		return 0, 0, false
	}
	host := planning.RecentHostMemory(func(metric, node string, sinceMS int64) (float64, bool) {
		rows, err := latest(metric, map[string]string{"node": node}, sinceMS)
		if err != nil || len(rows) == 0 {
			return 0, false
		}
		return rows[0].Value, true
	}, time.Now)
	return host(nodeUUID)
}

// releaseSleepHold lets requests wake the deployment's held sleepers without
// waking them (store.ReleaseSleepHolds): an operator's or a schedule's sleep
// becomes one a request ends, as the platform's own yields are. It answers the
// instances released, none when none was held.
func (a *apiHandlers) releaseSleepHold(w http.ResponseWriter, r *http.Request) {
	defer a.orders().Lock()()
	dep, ok := a.sleepEligibleDeployment(w, r)
	if !ok {
		return
	}
	released, err := a.d.Store.ReleaseSleepHolds(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if len(released) > 0 {
		a.operatorEvent(r, dep, store.EventSleepHoldReleased, map[string]any{"instances": released})
	}
	if released == nil {
		released = []string{}
	}
	writeJSON(w, http.StatusOK, dto.SleepHoldRelease{Released: released})
}
