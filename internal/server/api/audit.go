package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// audit is who makes the management request r, for the store to record with
// the write (ADR 0104 decision 2): the identity managementAuth resolved, the
// action of r's route, and the request id, addresses and credential reference
// the access log has. A request an agent sent for the user names the agent and
// has the id and addresses of the request the agent serves.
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
	origin := a.requestOrigin(r)
	mark, _ := r.Context().Value(auditMarkKey{}).(*store.AuditMark)
	return store.Audit{
		Tenant: tenant, ActorKind: kind, ActorUserID: id.claims.UserID, ActorName: id.claims.Username,
		OnBehalfOf: origin.agent, Action: routeActionName(r), RequestID: middleware.GetReqID(r.Context()),
		ClientAddr: origin.client, PeerAddr: origin.peer, CredentialRef: id.credentialRef(),
		Mark: mark,
	}
}

// requestOrigin is where a request came from.
type requestOrigin struct {
	// agent is what sent it for the user (the store.AuditBy values), empty for
	// the user. The server sets it where the agent's requests are made; no
	// part of a request can.
	agent string
	// client is the address of the client, and peer that of the socket when it
	// is another one, as the access log has them.
	client, peer string
}

// requestOriginKey holds the requestOrigin of a request the server makes to
// itself for an agent, which has no address of its own.
type requestOriginKey struct{}

func (a *apiHandlers) requestOrigin(r *http.Request) requestOrigin {
	if o, ok := r.Context().Value(requestOriginKey{}).(requestOrigin); ok {
		return o
	}
	o := requestOrigin{client: a.loginClientIP(r)}
	if peer := auth.PeerAddr(r); peer != o.client {
		o.peer = peer
	}
	return o
}

// asAgent is ctx for a request that agent makes to this server while it serves
// one that came from o. The request reports its writes on a mark of its own.
func (o requestOrigin) asAgent(ctx context.Context, agent string) context.Context {
	o.agent = agent
	return context.WithValue(context.WithValue(ctx, requestOriginKey{}, o), auditMarkKey{}, (*store.AuditMark)(nil))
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
