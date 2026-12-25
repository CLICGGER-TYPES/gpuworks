package api

import (
	"net/http"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// wakeWaitParams reads ?wait=, ?yield= and ?yield_level= (1 or 2, default 1),
// writing the response when they are invalid.
func wakeWaitParams(w http.ResponseWriter, r *http.Request) (deployment.WakeWait, bool) {
	how := deployment.WakeWait{YieldPref: yieldpolicy.LevelAuto}
	for name, into := range map[string]*bool{"wait": &how.Wait, "yield": &how.Yield} {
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
		how.YieldPref = yieldpolicy.LevelL2
	default:
		writeProductError(w, http.StatusBadRequest, ErrorSleepInvalidLevel, "sleep level must be 1 or 2", map[string]any{"level": raw})
		return how, false
	}
	return how, true
}

// writeWakeWaited answers a wake that waits or yields: 202 when sleepers wait
// for room, 200 when all of them fit.
func writeWakeWaited(w http.ResponseWriter, waited *deployment.WakeWaited) {
	status, result := http.StatusOK, dto.WakeWaitResult{
		Status: "waking", Woken: waited.Woken, Waiting: waited.Waiting,
		Yielded: waited.Yielded, YieldedHeld: waited.YieldedHeld, YieldedOtherTenants: waited.YieldedOtherTenants,
	}
	if len(waited.Waiting) > 0 {
		status, result.Status = http.StatusAccepted, "waiting"
	}
	writeJSON(w, status, result)
}
