package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// administratorRequired is the refusal of an action whose only missing part
// is the level: the action is an administrator's and the caller is not one.
var administratorRequired = productError(ErrorAdministratorRequired, "administrator role required", nil)

// actionNotAllowed is the refusal of action (of extension, for an
// extension's action) outside the caller's ceiling. A route's is built with
// the route.
func actionNotAllowed(action, extension string) error {
	params := map[string]any{"action": action}
	if extension != "" {
		params["extension"] = extension
	}
	return productError(ErrorActionNotAllowed, "this action is not allowed to the caller", params)
}

// ceilingGuard lets a request through when an action of scope and level is
// within its caller's role ceiling (auth.RoleCeiling), reading the identity
// managementAuth resolved. A missing level is answered 403
// ADMINISTRATOR_REQUIRED, as before actions existed; anything else 403 with
// refusal(r), ACTION_NOT_ALLOWED. It stands where the administrator check
// stood before actions: after authentication and the token rules, right
// before the handler.
func ceilingGuard(scope auth.ActionScope, level auth.ActionLevel, refusal func(*http.Request) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := r.Context().Value(identityKey{}).(identity)
		if !ok {
			writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
			return
		}
		switch auth.RoleCeiling(id.claims.Role, id.claims.InDefaultTenant(), scope, level) {
		case auth.CeilingAllows:
			next.ServeHTTP(w, r)
		case auth.CeilingAdministratorRequired:
			writeErr(w, http.StatusForbidden, administratorRequired)
		default:
			writeErr(w, http.StatusForbidden, refusal(r))
		}
	})
}

// levelGuard refuses, 403 ADMINISTRATOR_REQUIRED, a caller to whom an
// action of scope and level is refused only for its level, and lets every
// other request through: an extension route asks it where the administrator
// check stood, and ceilingGuard after the feature gate, so a caller outside
// the action's scope gets a hidden feature's 404 before its 403 (ADR 0101
// decision 7) while the default tenant's answers stay as they were.
func levelGuard(scope auth.ActionScope, level auth.ActionLevel, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := r.Context().Value(identityKey{}).(identity)
		if !ok {
			writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
			return
		}
		if auth.RoleCeiling(id.claims.Role, id.claims.InDefaultTenant(), scope, level) == auth.CeilingAdministratorRequired {
			writeErr(w, http.StatusForbidden, administratorRequired)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// actionGuard lets a request through when its caller may take core action
// act (auth.Claims.Decide): the role ceiling, then the action restrictions
// the identity carries (ADR 0101 decisions 4 to 6). It stands where
// ceilingGuard does; a missing level is 403 ADMINISTRATOR_REQUIRED, any
// other refusal 403 ACTION_NOT_ALLOWED, built once with the route. The
// allow path is one call that reads the claims and allocates nothing.
func actionGuard(act auth.Action, next http.Handler) http.Handler {
	refusal := actionNotAllowed(act.Name(), "")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := r.Context().Value(identityKey{}).(identity)
		if !ok {
			writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
			return
		}
		switch id.claims.Decide(act) {
		case auth.CeilingAllows:
			next.ServeHTTP(w, r)
		case auth.CeilingAdministratorRequired:
			writeErr(w, http.StatusForbidden, administratorRequired)
		default:
			writeErr(w, http.StatusForbidden, refusal)
		}
	})
}

// extensionActionGuard lets a request of extension's route through when the
// action restrictions leave its action to the caller (ADR 0101 decision
// 7); refusal is the route's ACTION_NOT_ALLOWED, built with the route. The
// route's access level has already stood for the role ceiling. Without the
// identity managementAuth resolves nothing passes, as for a core route.
func extensionActionGuard(extension, action string, refusal error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := r.Context().Value(identityKey{}).(identity)
		if !ok {
			writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
			return
		}
		if !id.claims.MayExtension(extension, action) {
			writeErr(w, http.StatusForbidden, refusal)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withRouteAction binds the core route method pattern (the full pattern,
// as the route inventory prints it) to the check of its action. A route on
// the list of routes without an action is served as it is; a route on
// neither list is a programming error, refused when the router is built.
// Only the /api/v1 routes are registered through it: the routes outside
// /api/v1 read no management identity and are all on the list, which
// TestEveryCoreRouteNamesAnActionOrTakesNone holds them to.
func withRouteAction(method, pattern string, h http.Handler) http.Handler {
	if act, ok := coreRouteAction(method, pattern); ok {
		return actionGuard(act, h)
	}
	if routeTakesNoAction(method, pattern) {
		return h
	}
	panic("api: core route " + method + " " + pattern + " names no action; add it to coreRouteActions (route_actions_table.go)")
}

// requireAction is the check of a second action a handler needs for part
// of a request (ADR 0101 decision 4), writing the refusal itself. It reads
// the identity managementAuth resolved, or authenticates when the handler
// is reached without it.
func (a *apiHandlers) requireAction(w http.ResponseWriter, r *http.Request, act auth.Action) bool {
	id, ok := a.requestIdentity(w, r)
	if !ok {
		return false
	}
	return writeCeilingRefusal(w, id.claims.Decide(act), act)
}

// writeCeilingRefusal writes the refusal of ceiling's answer for act and
// reports whether it allows.
func writeCeilingRefusal(w http.ResponseWriter, ceiling auth.Ceiling, act auth.Action) bool {
	switch ceiling {
	case auth.CeilingAllows:
		return true
	case auth.CeilingAdministratorRequired:
		writeErr(w, http.StatusForbidden, administratorRequired)
	default:
		writeErr(w, http.StatusForbidden, actionNotAllowed(act.Name(), ""))
	}
	return false
}

// coreRoutes registers core routes under prefix, binding each to the check
// of its action (withRouteAction) where its handler is: after every
// middleware the route is registered with.
type coreRoutes struct {
	chi.Router
	prefix string
	store  *store.Store // whether requests carry an audit mark (auditMark)
}

// bind checks the route's action, then opens the request's write ledger
// immediately before the handler (ADR 0147 decision 3 B): authentication,
// the session check and renewal, the origin check and the action check all
// come before it. Inside the ledger is only the request's audit mark.
func (c coreRoutes) bind(method, pattern string, h http.Handler) http.Handler {
	return withRouteAction(method, c.prefix+pattern, openLedger(method, c.prefix+pattern, auditMark(c.store, method, c.prefix+pattern, h)))
}

func (c coreRoutes) Get(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodGet, p, c.bind(http.MethodGet, p, h))
}

func (c coreRoutes) Post(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodPost, p, c.bind(http.MethodPost, p, h))
}

func (c coreRoutes) Put(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodPut, p, c.bind(http.MethodPut, p, h))
}

func (c coreRoutes) Patch(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodPatch, p, c.bind(http.MethodPatch, p, h))
}

func (c coreRoutes) Delete(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodDelete, p, c.bind(http.MethodDelete, p, h))
}

func (c coreRoutes) Method(method, p string, h http.Handler) {
	c.Router.Method(method, p, c.bind(method, p, h))
}

func (c coreRoutes) MethodFunc(method, p string, h http.HandlerFunc) { c.Method(method, p, h) }

// Handle mounts h for every method: its action is the "*" entry.
func (c coreRoutes) Handle(p string, h http.Handler) { c.Router.Handle(p, c.bind("*", p, h)) }

func (c coreRoutes) HandleFunc(p string, h http.HandlerFunc) { c.Handle(p, h) }

func (c coreRoutes) With(middlewares ...func(http.Handler) http.Handler) chi.Router {
	return coreRoutes{Router: c.Router.With(middlewares...), prefix: c.prefix, store: c.store}
}

func (c coreRoutes) Group(fn func(chi.Router)) chi.Router {
	return c.Router.Group(func(r chi.Router) { fn(coreRoutes{Router: r, prefix: c.prefix, store: c.store}) })
}

func (c coreRoutes) Route(string, func(chi.Router)) chi.Router {
	panic("api: a core route group is mounted with its full prefix, not Route")
}

func (c coreRoutes) Mount(string, http.Handler) {
	panic("api: a core route is registered with its method, not Mount")
}

// The other methods' shorthands bind as Method does.
func (c coreRoutes) Connect(p string, h http.HandlerFunc) { c.Method(http.MethodConnect, p, h) }
func (c coreRoutes) Head(p string, h http.HandlerFunc)    { c.Method(http.MethodHead, p, h) }
func (c coreRoutes) Options(p string, h http.HandlerFunc) { c.Method(http.MethodOptions, p, h) }
func (c coreRoutes) Trace(p string, h http.HandlerFunc)   { c.Method(http.MethodTrace, p, h) }
