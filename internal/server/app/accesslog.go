package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

const maxAccessLogBody = 64 << 10

// statusClientClosed is the status the access log records for a request
// whose client went away before anything was answered.
const statusClientClosed = 499

// slowHTTPRequestThreshold is the non-streaming request duration above which
// access logging emits an additional Warn record outside the Info bucket
// (GWKS-927). Tests may shorten it.
var slowHTTPRequestThreshold = rpccontext.AdmissionWaitBudget

var accessLogSensitiveFields = map[string]struct{}{
	"authorization": {}, "cookie": {}, "credentials": {}, "env": {},
	"extra_args": {}, "docker_args": {}, "pre_start_script": {},
}

// accessLogHandler emits one completion record for ordinary requests. Long
// lived SSE and WebSocket requests additionally get an opening record so an
// active connection is visible before it eventually closes.
func accessLogHandler(log *slog.Logger, next http.Handler) http.Handler {
	return accessLogHandlerFor(log, "", next)
}

// accessLogHandlerFor is accessLogHandler for a server whose data directory
// is dataDir: an error answering a full disk names it (api.writeErr).
func accessLogHandlerFor(log *slog.Logger, dataDir string, next http.Handler) http.Handler {
	return serverAccessLog(log, dataDir, nil, next)
}

// serverAccessLog is accessLogHandlerFor that names the client of a
// management write as proxies say (auth.ProxyTrust.ClientAddr, the address
// the login throttle uses), so the write can be traced to who sent it.
func serverAccessLog(log *slog.Logger, dataDir string, proxies *auth.ProxyTrust, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		requestID := "r" + strconv.FormatUint(middleware.NextRequestID(), 10)
		r.Header.Set("X-Request-ID", requestID)
		w.Header().Set("X-Request-ID", requestID)
		params := accessLogParams(r)
		stream := isStreamingRequest(r)
		if stream {
			log.Info("http stream opened", "request_id", requestID, "method", r.Method,
				"path", r.URL.Path, "remote", r.RemoteAddr)
		}

		rw := &accessResponseWriter{ResponseWriter: w, dataDir: dataDir}
		defer func() {
			message := "http request"
			if stream {
				message = "http stream closed"
			}
			status := rw.statusCode()
			clientClosed := errors.Is(r.Context().Err(), context.Canceled) && !rw.readEnded
			if clientClosed && !rw.written {
				// Nothing was answered: the client went away first. 499 is
				// the status logs conventionally give such a request.
				status = statusClientClosed
			}
			elapsed := time.Since(started)
			attrs := []any{"request_id", requestID, "method", r.Method, "path", r.URL.Path,
				"status", status, "bytes", rw.bytes, "duration_ms", elapsed.Seconds() * 1000}
			if clientClosed {
				// The request's own context was canceled: its failure, if
				// any, is neither a refusal nor an unknown outcome (ADR
				// 0147 decision 3 B).
				attrs = append(attrs, "outcome", "client_closed")
			}
			if params != "" {
				attrs = append(attrs, "params", params)
			}
			if rw.signIn || isManagementWrite(r) {
				attrs = appendClientAttrs(attrs, r, proxies, rw.credential)
			}
			if rw.evaluationOK != nil {
				attrs = append(attrs, "business_ok", *rw.evaluationOK, "evaluation_skipped", rw.evaluationSkipped)
			}
			if rw.errorCode != "" {
				attrs = append(attrs, "code", rw.errorCode)
				if len(rw.errorParams) > 0 {
					encoded, _ := json.Marshal(rw.errorParams)
					attrs = append(attrs, "error_params", string(encoded))
				}
			}
			log.Info(message, attrs...)
			if !stream && !isInferenceRequest(r) && !rw.hijacked && !isStreamingResponse(rw.Header()) && elapsed > slowHTTPRequestThreshold {
				// Non-streaming requests held past W get their own Warn kind so
				// ordinary Info "http request" log throttling never hides them
				// during a stall or failover (GWKS-927).
				log.Warn("slow http request", attrs...)
			}
		}()
		next.ServeHTTP(rw, r)
	})
}

// isManagementWrite is a request that changes something through the
// management API: a method other than GET, HEAD or OPTIONS under /api/. The
// gateway's /v1 requests are not: they carry their API key's records.
func isManagementWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return strings.HasPrefix(r.URL.Path, "/api/")
}

// appendClientAttrs adds who sent r: client_addr, the client as proxies say;
// peer_addr, the socket peer, when it is not the client (the request came
// through a trusted proxy); and credential, the session or platform token
// the request used or a sign-in opened (api.noteCredential), when one did.
func appendClientAttrs(attrs []any, r *http.Request, proxies *auth.ProxyTrust, credential string) []any {
	client := proxies.ClientAddr(r)
	attrs = append(attrs, "client_addr", client)
	if peer := auth.PeerAddr(r); peer != client {
		attrs = append(attrs, "peer_addr", peer)
	}
	if credential != "" {
		attrs = append(attrs, "credential", credential)
	}
	return attrs
}

func accessLogParams(r *http.Request) string {
	if r.Body == nil || (r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch) {
		return ""
	}
	// An upload's body is file content, whatever type the browser labels it
	// with: never read ahead of the handler, never logged.
	if isStorageFileTransfer(r) {
		return ""
	}
	// An inference body is the conversation itself: the platform does not keep
	// prompts or replies (the gateway's request records carry no text, and
	// the request ID in this record finds them), and reading it here would put
	// a parse of every gateway request on the hot path.
	if isInferenceRequest(r) {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return ""
	}
	original := r.Body
	prefix, err := io.ReadAll(io.LimitReader(original, maxAccessLogBody+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{Reader: io.MultiReader(bytes.NewReader(prefix), original), Closer: original}
	if err != nil || len(prefix) > maxAccessLogBody {
		return ""
	}
	var value any
	if json.Unmarshal(prefix, &value) != nil {
		return ""
	}
	redactAccessLogValue(value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func redactAccessLogValue(value any) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch text, isText := child.(string); {
			case sensitiveAccessLogField(key):
				typed[key] = "[REDACTED]"
			case accessLogHeadersField(key):
				typed[key] = redactAccessLogHeaders(child)
			case isText:
				typed[key] = redactAccessLogUserinfo(text)
			default:
				redactAccessLogValue(child)
			}
		}
	case []any:
		for i, child := range typed {
			if text, ok := child.(string); ok {
				typed[i] = redactAccessLogUserinfo(text)
				continue
			}
			redactAccessLogValue(child)
		}
	}
}

// accessLogHeadersField names a set of HTTP headers the server is told to
// send (the telemetry collector's): the names say what is configured, the
// values are credentials more often than not.
func accessLogHeadersField(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	return normalized == "headers" || strings.HasSuffix(normalized, "_headers")
}

// redactAccessLogHeaders keeps the header names and drops every value,
// whether the headers are a list of {name, value} or a map of name to value.
// Headers in any other shape are dropped whole: where the names end and the
// values begin is not known.
func redactAccessLogHeaders(headers any) any {
	switch typed := headers.(type) {
	case nil:
		return nil
	case map[string]any:
		for name := range typed {
			typed[name] = "[REDACTED]"
		}
		return typed
	case []any:
		for i, header := range typed {
			entry, ok := header.(map[string]any)
			if !ok {
				typed[i] = "[REDACTED]"
				continue
			}
			for key, value := range entry {
				if strings.ToLower(key) != "name" && value != nil {
					entry[key] = "[REDACTED]"
				}
			}
		}
		return typed
	}
	return "[REDACTED]"
}

// accessLogUserinfo is the user and password of a URL: what stands between
// the scheme and the last @ before the path, query or fragment begins (a
// password may itself hold an @).
var accessLogUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/?#\s]*@`)

func redactAccessLogUserinfo(text string) string {
	return accessLogUserinfo.ReplaceAllString(text, "${1}[REDACTED]@")
}

func sensitiveAccessLogField(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	if _, ok := accessLogSensitiveFields[normalized]; ok {
		return true
	}
	return strings.Contains(normalized, "password") ||
		strings.Contains(normalized, "secret") ||
		strings.Contains(normalized, "private_key") ||
		// An SSH key given to install an agent is a private key under
		// another name (ssh_key_pem).
		strings.Contains(normalized, "ssh_key") ||
		strings.Contains(normalized, "api_key") ||
		strings.Contains(normalized, "credential") ||
		normalized == "token" || strings.HasSuffix(normalized, "_token")
}

func isStreamingRequest(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") ||
		r.URL.Path == "/api/v1/events" ||
		(strings.HasPrefix(r.URL.Path, "/api/v1/instances/") && strings.HasSuffix(r.URL.Path, "/logs")) ||
		isStorageFileTransfer(r)
}

// isStorageFileTransfer matches a storage-files upload or download (ADR
// 0053): a transfer of arbitrary length, logged when it opens as well as when
// it ends.
// isInferenceRequest reports whether r is model traffic: the OpenAI-compatible
// gateway or the Playground's proxy to it.
func isInferenceRequest(r *http.Request) bool {
	return serverconfig.FunctionOf(r.URL.Path) == serverconfig.FunctionGateway ||
		strings.HasPrefix(r.URL.Path, "/api/v1/playground/v1/")
}

func isStorageFileTransfer(r *http.Request) bool {
	p := r.URL.Path
	return strings.HasPrefix(p, "/api/v1/storages/") &&
		(strings.HasSuffix(p, "/files/upload") || strings.HasSuffix(p, "/files/download"))
}

// isStreamingResponse reports response shapes whose duration is legitimately
// unbounded (SSE responses initiated without an Accept: text/event-stream
// request header, or attachment downloads).
func isStreamingResponse(h http.Header) bool {
	if mediaType, _, err := mime.ParseMediaType(h.Get("Content-Type")); err == nil && strings.EqualFold(mediaType, "text/event-stream") {
		return true
	}
	if disp, _, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil && strings.EqualFold(disp, "attachment") {
		return true
	}
	return false
}

type accessResponseWriter struct {
	http.ResponseWriter
	status  int
	bytes   int64
	written bool
	// errorCode and errorParams are the product error the response carries
	// (api.noteProductError).
	errorCode         string
	errorParams       map[string]any
	dataDir           string
	evaluationOK      *bool
	evaluationSkipped bool
	// credential and signIn are the credential the request used or opened
	// (api.noteCredential).
	credential string
	signIn     bool
	// readEnded marks a request whose body the server stopped reading
	// itself (api.noteServerEndedRead): net/http canceled its context with
	// that read, and the client did not go away.
	readEnded bool
	// hijacked marks a connection handed off via http.Hijacker (e.g. WebSocket).
	hijacked bool
}

// NoteCredential records the credential the request used; signIn marks a
// request that opened it.
func (w *accessResponseWriter) NoteCredential(ref string, signIn bool) {
	w.credential, w.signIn = ref, w.signIn || signIn
}

func (w *accessResponseWriter) NoteEvaluationOutcome(ok, skipped bool) {
	w.evaluationOK, w.evaluationSkipped = &ok, skipped
}

// ServerDataDir is the data directory of the server answering.
func (w *accessResponseWriter) ServerDataDir() string { return w.dataDir }

// NoteServerEndedRead records that the server ended the request body's
// read itself.
func (w *accessResponseWriter) NoteServerEndedRead() { w.readEnded = true }

// NoteProductError records the product error the response carries.
func (w *accessResponseWriter) NoteProductError(code string, params map[string]any) {
	w.errorCode, w.errorParams = code, params
}

func (w *accessResponseWriter) WriteHeader(code int) {
	if w.written {
		return
	}
	// Informational responses do not commit the final response. A protocol
	// upgrade is terminal, matching net/http's handling of 101.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.status = code
	w.written = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *accessResponseWriter) Write(p []byte) (int, error) {
	if !w.written {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *accessResponseWriter) Flush() {
	if !w.written {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *accessResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("http hijacking is not supported")
	}
	conn, rw, err := h.Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

func (w *accessResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *accessResponseWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
