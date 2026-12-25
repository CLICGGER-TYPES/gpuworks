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

// auditMark gives every request of a core route a mark of its own, which the
// store raises when a write of the request reports what it changed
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
		mark := &store.AuditMark{}
		r = r.WithContext(context.WithValue(r.Context(), auditMarkKey{}, mark))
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

// statusWriter notes the status a handler answered with.
type statusWriter struct {
	http.ResponseWriter
	status   int // 0 until the final status is written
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
