package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditOutcome records what a management request was refused or failed with
// (ADR 0104 decision 3), and the success of an extension's route that reported
// none itself (decision 5). It stands right behind the authentication, so it
// sees the refusals of the credential rules and of the action check too. who is
// the caller of the request. A request that named no caller, a 401 included,
// never gets here or leaves nothing; the access log has it.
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
		ext := auditedExtensionOf(r)
		r, mark := withAuditMark(r)
		watchAnswer(w, r, next, func(answer *statusWriter, panicked any) {
			a := who(r)
			if a.Action == "" || mark.NotOK() {
				return // a route without a name, or recorded where it happened
			}
			if outcomeLost(requestScopeOf(w), ext, answer, mark) {
				// This may be all that says so: it takes no turn behind
				// refusals, and a client that left does not matter.
				_ = st.AppendAudit(r.Context(), a, requestedObject(r, pattern), store.AuditResultFailed, messages.ErrorClusterWriteOutcomeUnknown) // logged and counted there
				return
			}
			if ext.owesOK(answer, mark, panicked) {
				_ = st.AppendAudit(r.Context(), a, store.AuditObject{}, store.AuditResultOK, "") // logged and counted there
				return
			}
			if result, code := outcomeOf(answer, panicked); result != "" {
				st.RecordRefusal(a, requestedObject(r, pattern), result, code, store.RefusalByActor(a))
			}
		})
	})
}

// outcomeLost reports whether the request may have changed something and no
// answer says what. Either a write of it said so (requestScope.noteOutcome), or
// it had sent a commit, a node RPC or a call when its client left without an
// answer. The second is not lost when the request recorded what it did or said
// that nothing changed, nor on an extension's exempt route, whose successes
// leave nothing either.
func outcomeLost(scope *requestScope, ext *auditedExtension, answer *statusWriter, mark *store.AuditMark) bool {
	if scope == nil {
		return false
	}
	if scope.mayHaveRun {
		return true
	}
	if answer.status != 0 || answer.hijacked || !scope.clientLeft() || scope.ledger.Empty() {
		return false
	}
	return !mark.Recorded() && !mark.Unchanged() && (ext == nil || !ext.exempt)
}

// watchAnswer serves r with next and then calls after, once, with the answer
// and with what the handler panicked with, nil when it returned. The panic goes
// on from there, which keeps its first stack for the log. A panic of after is
// not taken for one of the handler.
func watchAnswer(w http.ResponseWriter, r *http.Request, next http.Handler, after func(answer *statusWriter, panicked any)) {
	answer := &statusWriter{ResponseWriter: w}
	func() {
		defer func() {
			if p := recover(); p != nil {
				after(answer, p)
				panic(p)
			}
		}()
		next.ServeHTTP(answer, r)
	}()
	after(answer, nil)
}

// outcomeOf is the result and the code of the event of a request that was
// refused or failed, both empty for any other.
func outcomeOf(answer *statusWriter, panicked any) (result, code string) {
	switch panicked {
	case nil:
		return answer.outcome()
	case http.ErrAbortHandler:
		return "", ""
	}
	return store.AuditResultFailed, messages.ErrorInternal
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
