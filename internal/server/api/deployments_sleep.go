// deployments_sleep.go carries the sleep and wake orders for a deployment:
// the parameters and the answers. What the orders judge and write is
// deployment.SleepOrders.

package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// sleepOrders is the sleep and wake use cases in the request's tenant. match
// is a.deploymentUnitMatch for a wake and nil for the other orders: it reads
// the agent sessions, which their routes do without (ADR 0126 decision 3).
func (a *apiHandlers) sleepOrders(r *http.Request, match deployment.UnitMatcher) *deployment.SleepOrders {
	orders := a.orders()
	return deployment.NewSleepOrders(deployment.SleepOrderDeps{
		Read: a.inTenant(r), Store: a.d.Store, Lock: orders, TermWait: sleepTermReadyWait,
		Sightings: orders.Sightings(), HostMemory: a.hostMemory, Match: match,
	})
}

// sleepDeployment orders the deployment to sleep (?level=1|2, default 1;
// ?mode=wait|abort, default wait). ?role= orders only a PD deployment's
// instances of that role. ?wake_on_request= says whether a request wakes what
// the order puts to sleep; absent, the deployment decides
// (deployment.SleepTarget.Sleep). The lock is held until the answer.
func (a *apiHandlers) sleepDeployment(w http.ResponseWriter, r *http.Request) {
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
	target, err := turn.Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	wakes, ok := wakeOnRequestParam(w, r)
	if !ok {
		return
	}
	want := deployment.SleepWanted{Level: level, Mode: mode, Role: r.URL.Query().Get("role"), WakeOnRequest: wakes}
	slept, err := target.Sleep(want, a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sleepOrderDTO(slept, want))
}

// wakeOnRequestParam reads ?wake_on_request=true|false, whether a request
// wakes what an operator's sleep puts to sleep, nil when absent. It writes
// the response when invalid.
func wakeOnRequestParam(w http.ResponseWriter, r *http.Request) (*bool, bool) {
	raw := r.URL.Query().Get("wake_on_request")
	if raw == "" {
		return nil, true
	}
	wakes, err := strconv.ParseBool(raw)
	if err != nil {
		writeProductError(w, http.StatusBadRequest, ErrorSleepInvalidWakeOnRequest, "wake_on_request must be true or false", map[string]any{"wake_on_request": raw})
		return nil, false
	}
	return &wakes, true
}

// sleepTermReadyWait bounds how long an API sleep or yielding-wake request
// waits for a newly elected leader's controller term to start and clear wake
// sightings (GWKS-1097). Overridable in tests.
var sleepTermReadyWait = 5 * time.Second

// sleepOrderDTO is the answer to a sleep order written: instances names
// what it was for; an order that held instances back lists them with their
// code and params, and the instances it put to sleep.
func sleepOrderDTO(slept deployment.Slept, want deployment.SleepWanted) dto.SleepOrder {
	out := dto.SleepOrder{Status: "sleeping", Level: want.Level, Mode: want.Mode, Role: want.Role, Instances: slept.Named, WakeOnRequest: slept.WakeOnRequest}
	if len(slept.HeldBack) == 0 {
		return out
	}
	out.Instances = slept.Instances
	for _, h := range slept.HeldBack {
		out.HeldBack = append(out.HeldBack, dto.SleepHeldBack{Instance: h.Instance, ProductMessage: dto.ProductMessage{
			Code: h.Refusal.Code, Params: h.Refusal.Params, Message: messages.SleepRefusalFallback(h.Refusal.Code),
		}})
	}
	return out
}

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
// instances back (deployment.SleepTarget.Wake). ?role= wakes only a PD
// deployment's instances of that role. ?partial=true wakes the sleepers that
// fit and lists the rest with their shortfall instead of refusing them all.
// The parameters are read before the lock is taken, which is then held until
// the answer.
func (a *apiHandlers) wakeDeployment(w http.ResponseWriter, r *http.Request) {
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
	turn, err := a.sleepOrders(r, a.deploymentUnitMatch).LockForWake(r.Context(), how)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	defer turn.Unlock()
	target, err := turn.Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	woken, err := target.Wake(deployment.WakeWanted{Role: r.URL.Query().Get("role"), Partial: partial, WakeWait: how}, a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	if woken.Waited != nil {
		writeWakeWaited(w, woken.Waited)
		return
	}
	result := dto.WakeResult{Status: "waking"}
	if partial {
		result.Woken, result.Refused = woken.Instances, woken.Refused
	}
	writeJSON(w, http.StatusOK, result)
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
// waking them (deployment.SleepTarget.ReleaseHold). It answers the instances
// released, none when none was held.
func (a *apiHandlers) releaseSleepHold(w http.ResponseWriter, r *http.Request) {
	turn := a.sleepOrders(r, nil).Lock()
	defer turn.Unlock()
	target, err := turn.Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	released, err := target.ReleaseHold(a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.SleepHoldRelease{Released: released})
}
