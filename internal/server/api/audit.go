package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// audit is who makes the management request r, for the store to record with
// the write (ADR 0104 decision 2): the identity managementAuth resolved, the
// action of r's route and the request id the access log has.
func (a *apiHandlers) audit(r *http.Request) store.Audit {
	id, _ := r.Context().Value(identityKey{}).(identity)
	kind := store.AuditActorSession
	if id.token != nil {
		kind = store.AuditActorPlatformToken
	}
	tenant := store.TenantID(id.claims.TenantID)
	if id.claims.InDefaultTenant() {
		tenant = store.DefaultTenantID // claims without a tenant are its
	}
	return store.Audit{
		Tenant: tenant, ActorKind: kind, ActorUserID: id.claims.UserID, ActorName: id.claims.Username,
		Action: routeActionName(r), RequestID: middleware.GetReqID(r.Context()),
	}
}

// routeActionName is the action of the core route r was routed to (ADR 0101),
// empty for a route without one.
func routeActionName(r *http.Request) string {
	route := chi.RouteContext(r.Context())
	if route == nil {
		return ""
	}
	act, ok := coreRouteAction(r.Method, route.RoutePattern())
	if !ok {
		return ""
	}
	return act.Name()
}
