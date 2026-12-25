package api

import (
	"bufio"
	"context"
	"net"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditMarkKey holds the *store.AuditMark of a request.
type auditMarkKey struct{}

// auditMark gives every request of a core route a mark, unless auditOutcome
// already did, which the store raises when a write of the request reports what it changed
// (store.Audit.Mark). A write request answered with 2xx whose mark says
// nothing is a mistake of the route's code: it is logged and counted, and no
// event is made up for it (ADR 0104 decision 3). A route of auditExemptRoutes
// has nothing to report. A store that keeps no audit events leaves the handler
// as it is.
func auditMark(st *store.Store, method, pattern string, next http.Handler) http.Handler {
	if !st.KeepsAudit() {
		return next
	}
	exempt := auditExempts(method, pattern)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, mark := withAuditMark(r)
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if exempt {
			next.ServeHTTP(w, r)
			return
		}
		answer := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(answer, r)
		if mark.Recorded() || mark.Unchanged() || !answer.succeeded() {
			return
		}
		route := method + " " + pattern
		if method == "*" {
			route = r.Method + " " + pattern
		}
		st.AuditUnreported(r.Context(), route, middleware.GetReqID(r.Context()))
	})
}

// withAuditMark is r with a mark, the one it has or a new one.
func withAuditMark(r *http.Request) (*http.Request, *store.AuditMark) {
	if mark, _ := r.Context().Value(auditMarkKey{}).(*store.AuditMark); mark != nil {
		return r, mark
	}
	mark := &store.AuditMark{}
	return r.WithContext(context.WithValue(r.Context(), auditMarkKey{}, mark)), mark
}

// statusWriter notes the status and the product code a handler answered with.
type statusWriter struct {
	http.ResponseWriter
	status   int    // 0 until the final status is written
	code     string // as noted; it may be a plugin's and break the form of a code
	hijacked bool
}

// succeeded reports whether the request was answered with 2xx. A handler that
// wrote nothing answered 200, unless its client had gone away or it took the
// connection over.
func (s *statusWriter) succeeded() bool {
	if s.status == 0 {
		return !s.hijacked && !requestScopeOf(s).clientLeft()
	}
	return s.status >= 200 && s.status < 300
}

func (s *statusWriter) WriteHeader(code int) {
	// An informational answer is not the final one; a protocol upgrade is.
	if s.status == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

// NoteProductError keeps the code for the audit event, and hands it on with
// its parameters, which no event has, to the next writer that records them.
func (s *statusWriter) NoteProductError(code string, params map[string]any) {
	if s.status == 0 {
		s.code = code
	}
	noteProductError(s.ResponseWriter, code, params)
}

// Unwrap lets http.ResponseController and the noters reach the writers
// outside it.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Flush keeps server-sent events streaming.
func (s *statusWriter) Flush() {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	_ = http.NewResponseController(s.ResponseWriter).Flush()
}

// Hijack keeps websocket upgrades working.
func (s *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(s.ResponseWriter).Hijack()
	s.hijacked = s.hijacked || err == nil
	return conn, rw, err
}
