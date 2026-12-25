package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditOutcome records what a management request was refused or failed with
// (ADR 0104 decision 3). It stands right behind the authentication, so it sees
// the refusals of the credential rules and of the action check too. who is the
// caller of the request. A request that named no caller, a 401 included, never
// gets here or leaves nothing; the access log has it.
//
// It changes no answer. A store that keeps no audit events leaves the handler
// as it is.
func auditOutcome(st *store.Store, who func(*http.Request) store.Audit, next http.Handler) http.Handler {
	if !st.KeepsAudit() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pattern := matchedPattern(r)
		if !auditsOutcome(r.Method, pattern) {
			next.ServeHTTP(w, r)
			return
		}
		r, mark := withAuditMark(r)
		record := func(result, code string) {
			a := who(r)
			if result == "" || a.Action == "" || mark.NotOK() {
				return // nothing went wrong, a route of an extension, or recorded where it happened
			}
			obj := requestedObject(r, pattern)
			if code == messages.ErrorClusterWriteOutcomeUnknown {
				// The write may have taken effect, and this may be all that
				// says so: it takes no turn behind refusals.
				_ = st.AppendAudit(r.Context(), a, obj, result, code) // logged and counted there
				return
			}
			st.RecordRefusal(a, obj, result, code, store.RefusalByActor(a))
		}
		answer := &statusWriter{ResponseWriter: w}
		defer func() {
			// Panicking again from here keeps the stack of the first panic for
			// the log.
			if p := recover(); p != nil {
				if p != http.ErrAbortHandler {
					record(store.AuditResultFailed, messages.ErrorInternal)
				}
				panic(p)
			}
		}()
		next.ServeHTTP(answer, r)
		record(answer.outcome())
	})
}

// auditsOutcome reports whether a refusal or failure of the route is recorded:
// that of every write but the exempt ones, of a route that only says it was
// removed, and of the one GET behind managementAuth that acts.
func auditsOutcome(method, pattern string) bool {
	switch method {
	case http.MethodGet:
		return pattern == "/api/v1/nodes/{uuid}/terminal"
	case http.MethodHead, http.MethodOptions:
		return false
	}
	e, exempt := auditExemptionOf(method, pattern)
	return !exempt || e.category == auditRetiredRoute
}

// outcome is the result and the code of the audit event of the answer, both
// empty for an answer that leaves none: a success, a connection taken over, a
// request whose client left before it was answered, and a 401, which knows no
// caller.
func (s *statusWriter) outcome() (result, code string) {
	if s.hijacked || s.status < 400 || s.status == http.StatusUnauthorized {
		return "", ""
	}
	result, code = store.AuditResultRefused, s.code
	if s.status >= 500 {
		result = store.AuditResultFailed
	}
	if !auditlog.ValidCode(code) {
		code = messages.GenericErrorCode(s.status)
	}
	return result, code
}
