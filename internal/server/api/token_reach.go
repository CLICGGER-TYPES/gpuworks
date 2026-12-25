package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// tokenReach is a platform token's reach (auth.ActionReach): its scope
// takes an action when it reaches what the action does - a core action's
// declared effect (actionEffect, never below its routes as tokensWithinScope
// judges them), and for an extension's action what its mounted routes ask
// of a credential (extensionRule).
type tokenReach struct {
	token *store.PlatformToken
	// extensions is built once when the router mounts the extensions and
	// only read afterwards.
	extensions *extensionRules
}

// newTokenReach is token's reach, or nil for no token at all and for a
// token that reaches all its user may: a write token, unless an extension
// action has a route that needs a login session, which no token reaches.
func newTokenReach(token *store.PlatformToken, extensions *extensionRules) auth.ActionReach {
	if token == nil || token.Scope == store.PlatformTokenWrite && (extensions == nil || !extensions.session) {
		return nil
	}
	return &tokenReach{token: token, extensions: extensions}
}

func (r *tokenReach) Takes(a auth.Action) bool { return tokenMayTake(r.token, a) }

// TakesExtension is the bool of ExtensionRefusal, answered without
// building the refusal: a DTO asks it for every action field of every row.
func (r *tokenReach) TakesExtension(extension, action string) bool {
	return r.extensions.rule(extension, action).verdict(r.token) == reachTakes
}

// ExtensionRefusal is the answer of the action's routes to the token, as
// the guards of those routes write it (tokenRefusal, sessionRefusal).
func (r *tokenReach) ExtensionRefusal(extension, action string) *messages.ProductError {
	rule := r.extensions.rule(extension, action)
	switch rule.verdict(r.token) {
	case reachNeedsSession:
		return sessionRefusal(r.token)
	case reachBeyondScope:
		return tokenRefusal(r.token, rule.effect)
	}
	return nil
}

// extensionRules are what the routes of each compiled extension action ask
// of a credential, recorded as the router mounts them.
type extensionRules struct {
	actions map[extensionActionKey]extensionRule
	// session is whether any action has a route that needs a login
	// session: only then does a write token need a reach.
	session bool
}

type extensionActionKey struct{ extension, action string }

// extensionRule is what one extension action's routes ask of a credential.
// A public route asks nothing, so an action with public routes only has
// the zero rule.
type extensionRule struct {
	// scoped is whether a route of the action stands under the token rule
	// (tokensWithinScope), and effect the most such routes do, as the rule
	// judges each (routeEffect on the full pattern).
	scoped bool
	effect aihelper.Effect
	// session is whether a route of the action needs a login session
	// (sessionOnly), and sessionEffect the most such routes do.
	session       bool
	sessionEffect aihelper.Effect
}

// rule answers an action no mounted route takes - a dynamic plugin's, whose
// handler never sees the claims, or a name the extension misspelled - as
// irreversible, as routeEffect answers an unlisted route: a scope never
// reaches further because a route was not found.
func (x *extensionRules) rule(extension, action string) extensionRule {
	if x != nil {
		if rule, ok := x.actions[extensionActionKey{extension, action}]; ok {
			return rule
		}
	}
	return extensionRule{scoped: true, effect: effectIrreversible}
}

type reachVerdict uint8

const (
	reachTakes reachVerdict = iota
	reachBeyondScope
	reachNeedsSession
)

// verdict is how the action's routes answer t, a token. The answer is the
// one of the action's write route, the route that does the most (a route
// that needs a session before one of the same effect that does not); when
// that route lets t through and another refuses it, the other's. So an
// action is taken only when every route of it lets t through.
func (x extensionRule) verdict(t *store.PlatformToken) reachVerdict {
	switch {
	case x.session && (!x.scoped || effectOrder(x.sessionEffect) >= effectOrder(x.effect)):
		return reachNeedsSession
	case x.scoped && !tokenAllows(t, x.effect):
		return reachBeyondScope
	case x.session:
		return reachNeedsSession
	}
	return reachTakes
}

func effectOrder(e aihelper.Effect) int {
	switch e {
	case effectRead:
		return 0
	case effectRecoverable:
		return 1
	}
	return 2
}

// note records what extension's route spec asks of a credential under the
// route's action: nothing for a public route, a login session for a
// session-only one, and otherwise a scope that reaches its effect.
func (x *extensionRules) note(extension string, spec RouteSpec) {
	key := extensionActionKey{extension, extensionRouteAction(extension, spec)}
	rule := x.actions[key]
	e := routeEffect(spec.Method, "/api/v1"+spec.Pattern, nil)
	switch spec.Access {
	case AccessPublic:
	case AccessAdminSession:
		if !rule.session || effectOrder(e) > effectOrder(rule.sessionEffect) {
			rule.sessionEffect = e
		}
		rule.session, x.session = true, true
	default:
		if !rule.scoped || effectOrder(e) > effectOrder(rule.effect) {
			rule.effect = e
		}
		rule.scoped = true
	}
	x.actions[key] = rule
}

// canRequest projects the current management identity onto a DTO's action
// fields (ADR 0101 decision 11): whether it is offered act, a write, now -
// the role, the restrictions and the token's scope (auth.Claims.Offers).
// The route of the write checks the identity again when it is called.
func canRequest(r *http.Request, act auth.Action) bool {
	id, ok := r.Context().Value(identityKey{}).(identity)
	return ok && id.claims.Offers(act) && !isAssistantRead(r)
}

// offersCredential reports whether the caller is offered act, an action
// that hands out a credential, so that an answer may carry it: the claims'
// Offers - the role, the restrictions and the token's reach - and never the
// assistant's read. The claims are the request's identity, read again when
// a handler runs without the management middleware.
func (a *apiHandlers) offersCredential(r *http.Request, act auth.Action) bool {
	claims, ok := a.claimsFromRequest(r)
	return ok && claims.Offers(act) && !isAssistantRead(r)
}

// enrollmentOffered reports whether the caller is offered a cluster's
// enrollment token in an answer: offered clusters.manage, whose credential
// reads are irreversible (credentialReads), so a write token or a login
// session, never a read or a recoverable token, nor the assistant.
func (a *apiHandlers) enrollmentOffered(r *http.Request) bool {
	return a.offersCredential(r, auth.ActionClustersManage)
}
