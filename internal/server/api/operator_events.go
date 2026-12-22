package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// operatorEvent records an operator's order on the deployment's timeline, with
// the user who gave it as params["actor"] when the request names one. The
// platform's own actions (the controller, the automation) are recorded without
// an actor: nobody ordered them.
//
// The event goes on dep's timeline in dep's tenant (ADR 0099 decision 2),
// which is not always the caller's: a node's eviction, a platform action,
// writes on every deployment the node serves, whatever its tenant.
func (a *apiHandlers) operatorEvent(r *http.Request, dep *store.Deployment, code string, params map[string]any) {
	a.operatorEventOfKind(r, dep, operatorEventKind(code), code, params)
}

// operatorEventOfKind is operatorEvent for an order whose kind the code does
// not decide: one the scheduling history does not list and that is not a
// placement outcome either, so it stays out of EventKindSchedule.
func (a *apiHandlers) operatorEventOfKind(r *http.Request, dep *store.Deployment, kind, code string, params map[string]any) {
	a.d.Store.AddDeploymentEventCode(dep.TenantID, dep.ID, kind, code, a.withActor(r, params))
}

// withActor is params with the user the request names as "actor".
func (a *apiHandlers) withActor(r *http.Request, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	if name := a.operatorName(r); name != "" {
		params["actor"] = name
	}
	return params
}

// operatorName is the user the request names, "" when it names none.
func (a *apiHandlers) operatorName(r *http.Request) string {
	if claims, ok := a.claimsFromRequest(r); ok {
		return claims.Username
	}
	return ""
}

// operatorEventKind is the kind the scheduling history's catalogue writes an
// order with (store.SchedulingEventKind): the orders recorded only for the
// history (a replica count, sleep, wake) stay out of EventKindSchedule, whose
// newest entry is what a deployment's placement status reports, while the
// restarts and retries that were recorded there before stay there. A code the
// catalogue does not list is a schedule entry.
func operatorEventKind(code string) string {
	if kind, ok := store.SchedulingEventKind(code); ok {
		return kind
	}
	return store.EventKindSchedule
}

// sleepOrderedRecord is the entry an operator's sleep order is written with
// (planning.OrderSleep), in the same transaction as the order. scope says what
// the order named: the whole deployment, one PD role or one replica; instances
// are the ones the order was stamped on when it named them; wakeOnRequest
// whether a request wakes them (false: the sleep is held).
func (a *apiHandlers) sleepOrderedRecord(r *http.Request, level int, mode, scope, role string, instances []string, wakeOnRequest bool) store.EventRecord {
	params := map[string]any{"level": level, "mode": mode, "scope": scope, "wake_on_request": wakeOnRequest}
	if role != "" {
		params["role"] = role
	}
	if len(instances) > 0 {
		params["instances"] = instances
	}
	return store.EventRecord{
		Kind:   operatorEventKind(store.EventSleepOrdered),
		Code:   store.EventSleepOrdered,
		Params: a.withActor(r, params),
	}
}

// wakeOrdered is the entry an operator's wake order is written with
// (planning.OrderWake): WAKE_ORDERED naming the instances it started waking,
// in the same transaction as the order. An order that woke none (all of them
// wait for room) leaves no entry here, since the wait has its own.
func (a *apiHandlers) wakeOrdered(r *http.Request) store.WakeRecord {
	return store.WakeRecord{Code: store.EventWakeOrdered, Params: a.withActor(r, nil)}
}
