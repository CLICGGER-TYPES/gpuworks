package auth

import "gpuworks.ai/gpuworks/internal/server/messages"

// ActionReach is how far the request's credential reaches past what its
// user may: a platform token's scope (ADR 0041, ADR 0133) reaches only the
// actions whose effect is within the scope - a core action's effect as the
// server registers it for the action, an extension action's by the routes
// it mounted - and no token reaches an extension action that has a route
// needing a login session. The server fills it when it authenticates a
// platform token that does not reach everything its user may; a login
// session carries none.
//
// It narrows what the caller is offered (Offers), never what a route lets
// through: a request is checked against its own route's effect when it is
// made, so a preview of a write stays open to a read token while the action
// is not offered.
type ActionReach interface {
	// Takes reports whether core action a's registered effect is within the
	// reach; an action with no registered effect is irreversible.
	Takes(a Action) bool
	// TakesExtension reports whether every route of extension's action is
	// within the reach.
	TakesExtension(extension, action string) bool
	// ExtensionRefusal is what the credential is answered by the routes of
	// extension's action: the code and parameters the write route's own
	// guard writes or, when that route lets the credential through and
	// another of the action does not, the other's. Nil exactly when
	// TakesExtension.
	ExtensionRefusal(extension, action string) *messages.ProductError
}

// Offers reports whether the caller is offered action a now: what DTO
// action fields and the console's action set show (ADR 0101 decision 11).
// It is May narrowed by the credential's reach, so a field never offers
// what the request's token would be refused.
func (c Claims) Offers(a Action) bool {
	return c.May(a) && (c.Reach == nil || c.Reach.Takes(a))
}

// OffersExtension is Offers for action of extension's namespace: what the
// restrictions leave to the caller (MayExtension) narrowed by the
// credential's reach. The route's access level, the role ceiling of an
// extension's action, is the extension's to have checked: a handler only
// runs for a caller the route's level lets in.
func (c Claims) OffersExtension(extension, action string) bool {
	return c.MayExtension(extension, action) && (c.Reach == nil || c.Reach.TakesExtension(extension, action))
}

// ExtensionReachRefusal is why the caller's credential does not reach
// action of extension's namespace, nil when it does: the refusal - code
// and parameters - the server answers when this caller requests the
// action's write route (the route of the action that does the most), so a
// DTO's refusal field and the route say the same thing. A token whose
// scope does not reach the route is answered as the token rule answers it;
// any token is answered PLATFORM_TOKEN_NOT_ALLOWED for a route that needs
// a login session. When the write route lets the token through and another
// route of the action refuses it, the refusal is that route's. An action
// on public routes only asks nothing of a credential. A login session
// gets nil.
//
// It answers for the credential only, the check a route makes first. What
// the restrictions leave to the caller is MayExtension's to answer, and an
// action is offered (OffersExtension) when both agree.
func (c Claims) ExtensionReachRefusal(extension, action string) *messages.ProductError {
	if c.Reach == nil {
		return nil
	}
	return c.Reach.ExtensionRefusal(extension, action)
}
