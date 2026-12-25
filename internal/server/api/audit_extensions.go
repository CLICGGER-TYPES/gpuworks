package api

import (
	"context"
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// AuditExempt is why a success of an extension's write route leaves no audit
// event, a closed set (ADR 0104, 2026-12-20 revision, item 4). A route that
// changes the database, uses a credential or reaches a node declares none. Its
// refusals and failures are recorded all the same.
type AuditExempt uint8

const (
	// AuditExemptNone: the route's successes are recorded.
	AuditExemptNone AuditExempt = iota
	// ReadOnlyComputePost: a computation in the server that is a POST only for
	// its body. It writes nothing and reaches nothing outside the server.
	ReadOnlyComputePost
	// AuditedSessionChunk: a chunk of an upload whose session is audited.
	AuditedSessionChunk
)

func (e AuditExempt) String() string {
	switch e {
	case ReadOnlyComputePost:
		return "read-only-compute-post"
	case AuditedSessionChunk:
		return "audited-session-chunk"
	}
	return "none"
}

// MarkAuditUnchanged says that the write request of ctx found nothing to
// change, so that its success leaves no event. It does nothing for a context
// without such a request, or when an event was recorded.
func MarkAuditUnchanged(ctx context.Context) {
	mark, _ := ctx.Value(auditMarkKey{}).(*store.AuditMark)
	mark.NoteUnchanged()
}

// auditedExtension is what the audit events of an extension's route say about
// it.
type auditedExtension struct {
	name   string
	action string
	exempt bool
}

type auditedExtensionKey struct{}

// auditedExtensionRoute is the route of extension name for its events. Their
// action is the declared one, or <name>.<method in lower case> for a route
// that declares none or one that does not begin with the extension's name, so
// an extension never writes under the name of another one. Nothing here keeps an
// extension from having the name of a core resource, whose actions look the
// same.
func auditedExtensionRoute(name, method, action string, exempt AuditExempt) *auditedExtension {
	if !strings.HasPrefix(action, name+".") || !auditlog.ValidAction(action) {
		action = name + "." + strings.ToLower(method)
	}
	return &auditedExtension{name: name, action: action, exempt: exempt != AuditExemptNone}
}

// onAuditedRoute serves h, the whole chain of a compiled extension's route,
// with the route known to auditOutcome and auditPublicOK.
func (a *apiHandlers) onAuditedRoute(name string, spec RouteSpec, h http.Handler) http.Handler {
	if !a.d.Store.KeepsAudit() || isReadMethod(spec.Method) {
		return h
	}
	ext := auditedExtensionRoute(name, spec.Method, spec.Action, spec.AuditExempt)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, ext.onRoute(r)) })
}

// onRoute is r on the route ext.
func (ext *auditedExtension) onRoute(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), auditedExtensionKey{}, ext))
}

// auditedExtensionOf is the extension route r is on, nil on a route of the
// core, also when an extension's handler made the request.
func auditedExtensionOf(r *http.Request) *auditedExtension {
	if !strings.HasPrefix(matchedPattern(r), "/api/v1"+extensionRoot+"/") {
		return nil
	}
	ext, _ := r.Context().Value(auditedExtensionKey{}).(*auditedExtension)
	return ext
}

// owesOK reports whether the core records a success of the route by itself:
// the request was answered 2xx, and the extension neither recorded an event
// nor said that nothing changed. panicked is what the handler ended with; an
// answer that was cut off after its status is a success as far as anybody
// knows.
func (ext *auditedExtension) owesOK(answer *statusWriter, mark *store.AuditMark, panicked any) bool {
	if ext == nil || ext.exempt || mark.Recorded() || mark.Unchanged() || mark.NotOK() {
		return false
	}
	if panicked != nil {
		return panicked == http.ErrAbortHandler && answer.status/100 == 2
	}
	return answer.succeeded()
}

// auditPublicOK records the successes of the write routes of extensions that
// anyone may call, within limits (store.AppendPublicAudit). It stands inside
// the rate limit of the route. Nobody is signed in: the actor is the
// extension, the tenant the default one, and a refusal leaves nothing, like a
// 401.
func (a *apiHandlers) auditPublicOK(next http.Handler) http.Handler {
	if !a.d.Store.KeepsAudit() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ext := auditedExtensionOf(r)
		if ext == nil || isReadMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		r, mark := withAuditMark(r)
		watchAnswer(w, r, next, func(answer *statusWriter, panicked any) {
			if !ext.owesOK(answer, mark, panicked) {
				return
			}
			by := a.publicAudit(r, ext)
			a.d.Store.AppendPublicAudit(r.Context(), by, clientGroup(by.ClientAddr))
		})
	})
}
