package api

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// The write ledger at the API (ADR 0147 decision 3 B). Every request the
// router serves carries a requestScope in its response writer chain, so
// writeErr can read what the request is and has done; the ledger itself is
// opened innermost, where the route's handler begins (after authentication,
// the session check and renewal, the origin check and the action check),
// and travels on the request's context to the places that mark it: the
// database connection layer before a COMMIT, the hub before a node RPC that
// is not read-only, the outbound clients before a call that is not a read.

// requestScope is what writeErr knows about the request it answers: its
// context, the route's key ("GET /api/v1/settings") and the ledger, once the
// handler began. A scope without a ledger is a request answered before its
// handler; a writer chain without a scope at all is one writeErr cannot
// place, and a refusal there fails closed (refusalStands). Only WriteError,
// used in front of the router, says "before the handler" for a writer of its
// own.
type requestScope struct {
	http.ResponseWriter
	ctx    context.Context
	route  string
	ledger *rpccontext.Ledger
	// readEnded is set when the server itself stopped reading the request's
	// body (its own read deadline ran out): net/http cancels the request's
	// context on that read error as well, and the client is still there.
	readEnded bool
	// mayHaveRun is set by noteOutcome.
	mayHaveRun bool
}

// answerScope puts a requestScope at the outside of every request the
// router serves: what writeErr needs to know of the request it answers, its
// context and, once the route's handler began, its write ledger (ADR 0147
// decision 3 B).
func answerScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := rpccontext.WithAdmissionWait(r.Context(), rpccontext.AdmissionWaitBudget)
		next.ServeHTTP(&requestScope{ResponseWriter: w, ctx: ctx}, r.WithContext(ctx))
	})
}

// Unwrap lets http.ResponseController and the noters reach the writers
// outside it.
func (s *requestScope) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Flush keeps server-sent events streaming through the scope.
func (s *requestScope) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack keeps websocket upgrades (the web terminal) working through the
// scope.
func (s *requestScope) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response does not support hijacking")
	}
	return h.Hijack()
}

// requestScopeOf finds the request's scope in w's wrapping chain.
func requestScopeOf(w http.ResponseWriter) *requestScope {
	for w != nil {
		if scope, ok := w.(*requestScope); ok {
			return scope
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = unwrapper.Unwrap()
	}
	return nil
}

// openLedger opens the request's write ledger where route's handler begins.
// The route's key is method and pattern, as the route tables
// (route_ledger.go) name it; a pattern bound for every method takes the
// request's. Nothing before it is in the ledger: a refusal there was made
// before the handler.
func openLedger(method, pattern string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := method + " " + pattern
		if method == "*" || method == "" {
			route = r.Method + " " + pattern
		}
		r, end := beginLedger(w, r, route)
		defer end()
		next.ServeHTTP(w, r)
	})
}

// beginLedger opens r's write ledger for route and records both on the
// request's scope; end closes the ledger once the handler returned. A
// request the server makes to itself while serving another keeps the outer
// request's ledger (rpccontext.Open) and answers by its own route.
func beginLedger(w http.ResponseWriter, r *http.Request, route string) (*http.Request, func()) {
	ctx, ledger, end := rpccontext.OpenLedger(r.Context())
	if scope := requestScopeOf(w); scope != nil && scope.ledger == nil {
		scope.route, scope.ledger = route, ledger
	}
	if !readRoutes[route] && !ledgerCompleteRoutes[route] {
		// A route whose writes are not proven to reach the ledger may commit on
		// a context of its own or change local disk; cutting it after its
		// handler began cannot answer a retryable 503 (ADR 0147 decisions 2 and 3 B).
		rpccontext.MarkOutcomeUnknown(ctx)
	}
	return r.WithContext(ctx), end
}

// clientLeft reports a request whose own context was canceled: its client
// went away. Its failure is neither a refusal nor an unknown outcome, and
// nothing is written for it (ADR 0147 decision 3 B, phase classification).
// A context canceled because the server ended the body's read itself is not
// the client leaving: net/http cancels the request's context on every
// connection read error, its own read deadline included (readEnded).
func (s *requestScope) clientLeft() bool {
	return s != nil && !s.readEnded && s.ctx != nil && errors.Is(s.ctx.Err(), context.Canceled)
}

// NoteServerEndedRead records that the server ended the body's read itself.
func (s *requestScope) NoteServerEndedRead() { s.readEnded = true }

// serverReadEnder is a writer that records the server ending a request
// body's read itself: the request's scope, and the access log, which would
// otherwise take the canceled context for a client that went away.
type serverReadEnder interface{ NoteServerEndedRead() }

// noteServerEndedRead tells every writer in w's chain that records it that
// the server ended the request body's read itself: its own read deadline
// ran out, which cancels the request's context, though the client stayed
// and still reads the answer.
func noteServerEndedRead(w http.ResponseWriter) {
	for w != nil {
		if ender, ok := w.(serverReadEnder); ok {
			ender.NoteServerEndedRead()
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}

// refusalStands reports whether a refusal with code may still be answered
// as one, 503 "nothing ran here" (ADR 0147 decision 3 B): it was made before
// the handler; or nothing that may change something was marked and the
// route is a read route or one whose every send reaches the ledger; or
// nothing was marked and the route registers this code as a refusal before
// work. Not the HTTP method, and no idempotent class. No scope at all is a
// writer no router placed (a router built without answerScope): nothing
// says the request did not run, so the refusal does not stand.
func (s *requestScope) refusalStands(code string) bool {
	if s == nil {
		return false
	}
	if s.ledger == nil {
		return true
	}
	if !s.ledger.Empty() {
		return false
	}
	return readRoutes[s.route] || ledgerCompleteRoutes[s.route] || refusalsBeforeWork[s.route][code]
}

// noteOutcome remembers that the request was ended by err though it may have
// changed something: err says so of a write itself, or refuses a request that
// had already sent a commit, a node RPC or a call. A refusal with an empty
// ledger is answered CLUSTER_WRITE_OUTCOME_UNKNOWN on most routes as well
// (refusalStands), but there nothing is known to have been sent. Nor is what a
// plugin declares about itself taken for the server's own knowledge.
func (s *requestScope) noteOutcome(err error, declared bool) {
	if s == nil || declared {
		return
	}
	var refusal *messages.Refusal
	if outcomeUnknown(err) || errors.As(err, &refusal) && !s.ledger.Empty() {
		s.mayHaveRun = true
	}
}

// outcomeUnknownAfter is what a refusal becomes once the request may have
// changed something before it: CLUSTER_WRITE_OUTCOME_UNKNOWN, with the code
// that refused in refused_code. It wraps the refusal, so errors.Is still
// reaches its cause.
func outcomeUnknownAfter(refusal *messages.Refusal) error {
	return messages.WrapProductError(messages.ErrorClusterWriteOutcomeUnknown,
		"the request may have taken effect before the cluster refused it ("+refusal.Code()+"); read the result back before doing it again",
		map[string]any{"refused_code": refusal.Code()}, refusal)
}
