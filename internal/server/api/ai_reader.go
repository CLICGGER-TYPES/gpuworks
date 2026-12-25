package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
)

// maxAIReadBytes bounds one response the assistant reads in process; the
// tools cut what they show far below it.
const maxAIReadBytes = 8 << 20

var errAIReadTooLarge = errors.New("response larger than the assistant reads")

// assistantReadKey marks a request context as an assistant read. It is a
// context value, not a header, so no client can set it; handlers whose
// answer carries a secret for administrators (the Kubernetes enrollment
// token) leave it out when it is set, so a model never sees it.
type assistantReadKey struct{}

// isAssistantRead reports whether the request is the assistant's read.
func isAssistantRead(r *http.Request) bool {
	v, _ := r.Context().Value(assistantReadKey{}).(bool)
	return v
}

// aiReader is the assistant's aihelper.APIReader for one request: it serves
// GET requests and the fixed connection diagnostic through the same router,
// as the user who asked. Their Authorization header and cookies go with each
// request, so the auth middleware applies the same permissions as for the UI.
type aiReader struct {
	mux     *chi.Mux
	header  http.Header
	cookies []*http.Cookie
	routes  func() []string
	// denied reports the extension routes the assistant may not read.
	denied func(pattern string) bool
	// log records every read with who asked; nil drops the record.
	log  *slog.Logger
	user string
	// agent (a store.AuditBy value) is what sends the requests, origin where
	// the request it serves came from, and requestID that request's id: each
	// request the reader makes carries the three, so an event of its write
	// leads to the access log line of the request that caused it.
	agent     string
	origin    requestOrigin
	requestID string
}

// apiReaderFor is the reader of agent (a store.AuditBy value) for a request
// the asking user made.
func (a *apiHandlers) apiReaderFor(r *http.Request, agent string) aihelper.APIReader {
	header := http.Header{}
	if v := r.Header.Get("Authorization"); v != "" {
		header.Set("Authorization", v)
	}
	if v := r.Header.Get("Accept-Language"); v != "" {
		header.Set("Accept-Language", v)
	}
	user := ""
	if claims, ok := a.claimsFromRequest(r); ok {
		user = claims.Username
	}
	return &aiReader{mux: a.mux, header: header, cookies: r.Cookies(), routes: a.getRoutes, denied: a.aiDenied, log: a.d.Log, user: user,
		agent: agent, origin: a.requestOrigin(r), requestID: middleware.GetReqID(r.Context())}
}

func (rd *aiReader) Route(path string) string {
	if rd.mux == nil {
		return ""
	}
	return rd.mux.Find(chi.NewRouteContext(), http.MethodGet, path)
}

func (rd *aiReader) Routes() []string { return rd.routes() }

func (rd *aiReader) Get(ctx context.Context, path string, query url.Values) (int, []byte, error) {
	if rd.mux == nil {
		return 0, nil, errors.New("api router not wired")
	}
	pattern := rd.Route(path)
	if !cleanAPIPath(path) || pattern == "" || !aihelper.Readable(pattern) || (rd.denied != nil && rd.denied(pattern)) {
		return 0, nil, errors.New("not a readable API route: " + path)
	}
	target := path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	return rd.readRequest(ctx, http.MethodGet, target, pattern)
}

// Classify is the route and effect of a non-GET request the assistant's
// tools would make (aihelper.APIWriter): only core routes the effect table
// lists, and none kept for the console (assistantKeptWrites).
func (rd *aiReader) Classify(method, path string, query url.Values) (string, aihelper.Effect, error) {
	if rd.mux == nil {
		return "", "", errors.New("api router not wired")
	}
	if !cleanAPIPath(path) {
		return "", "", fmt.Errorf("%w: %q is not a plain API path", aihelper.ErrNotChangeable, path)
	}
	pattern := rd.mux.Find(chi.NewRouteContext(), method, path)
	key := method + " " + pattern
	if _, listed := routeEffects[key]; pattern == "" || !listed {
		return "", "", fmt.Errorf("%w: no %s endpoint %s; find one with search_api", aihelper.ErrNotChangeable, method, path)
	}
	if why, kept := assistantKeptWrites[key]; kept {
		return "", "", fmt.Errorf("%w: %s %s is for the console only (%s); tell the user to do it there", aihelper.ErrNotChangeable, method, pattern, why)
	}
	return pattern, routeEffect(method, pattern, query), nil
}

// cleanAPIPath reports whether path is served as the very route the router
// matches it to: an absolute path with no fragment, query, percent-encoding
// or dot segment. A path that is not would be classified as one route and,
// once parsed into a request, served as another (a "#" would hide the rest
// of the path from the request but not from the match), so the assistant's
// requests only ever use plain paths.
func cleanAPIPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "#?%\\") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	u, err := url.Parse(path)
	return err == nil && u.Path == path && u.RawPath == ""
}

// Send makes a non-GET request as the asker, once Classify allows it. A
// body refused with 400 comes back with the shape of the type the handler
// decoded it into (request_schema.go).
func (rd *aiReader) Send(ctx context.Context, method, path string, query url.Values, body []byte) (aihelper.APIResponse, error) {
	pattern, effect, err := rd.Classify(method, path, query)
	if err != nil {
		return aihelper.APIResponse{}, err
	}
	target := path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	ctx, note := withRequestTypeNote(ctx)
	status, answer, err := rd.request(ctx, method, target, pattern, body)
	if rd.log != nil && effect != aihelper.EffectRead {
		rd.log.Info("ai api write", slog.String("user", rd.user), slog.String("method", method), slog.String("route", pattern), slog.String("target", target),
			slog.String("effect", string(effect)), slog.Int("status", status))
	}
	resp := aihelper.APIResponse{Status: status, Body: answer}
	if status == http.StatusBadRequest && note.typ != nil {
		resp.Shape = requestShape(note.typ)
	}
	return resp, err
}

// WriteRoutes are the non-GET routes the assistant's tools may call, with
// their effects.
func (rd *aiReader) WriteRoutes() map[string]aihelper.Effect { return assistantWriteRoutes() }

var assistantWriteRoutes = sync.OnceValue(func() map[string]aihelper.Effect {
	out := map[string]aihelper.Effect{}
	for key, effect := range routeEffects {
		if _, kept := assistantKeptWrites[key]; !kept {
			out[key] = effect
		}
	}
	return out
})

// readRequest is shared only by the GET reader and the fixed connection probe.
// Callers decide the allowed operation before forwarding the asker's identity.
func (rd *aiReader) readRequest(ctx context.Context, method, target, pattern string) (int, []byte, error) {
	return rd.request(ctx, method, target, pattern, nil)
}

// request runs one in-process request as the asker; body, when set, is sent
// as JSON.
func (rd *aiReader) request(ctx context.Context, method, target, pattern string, body []byte) (int, []byte, error) {
	// The read runs inside the asker's own request, whose context carries
	// chi's routing state for /ai/ask; a mux that finds routing state routes
	// as a mounted sub-router and would resolve the read against the wrong
	// path. Each read starts its own routing.
	ctx = context.WithValue(ctx, chi.RouteCtxKey, (*chi.Context)(nil))
	ctx = context.WithValue(ctx, assistantReadKey{}, true)
	ctx = rd.origin.asAgent(ctx, rd.agent)
	var reqBody io.Reader = http.NoBody
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reqBody)
	if err != nil {
		return 0, nil, err
	}
	req.Header = rd.header.Clone()
	if rd.requestID != "" {
		req.Header.Set(middleware.RequestIDHeader, rd.requestID)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, c := range rd.cookies {
		req.AddCookie(c)
	}
	w := &capturedResponse{header: http.Header{}, status: http.StatusOK}
	start := time.Now().UTC()
	rd.mux.ServeHTTP(w, req)
	if rd.log != nil {
		rd.log.Info("ai api read", slog.String("user", rd.user), slog.String("route", pattern), slog.String("target", target), slog.String("method", method),
			slog.Int("status", w.status), slog.Int("bytes", w.body.Len()), slog.Int64("ms", time.Since(start).Milliseconds()), slog.Bool("too_large", w.over))
	}
	if w.over {
		return w.status, nil, errAIReadTooLarge
	}
	return w.status, w.body.Bytes(), nil
}

// capturedResponse keeps one in-process response, up to maxAIReadBytes.
type capturedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	over   bool
}

func (c *capturedResponse) Header() http.Header  { return c.header }
func (c *capturedResponse) WriteHeader(code int) { c.status = code }
func (c *capturedResponse) Write(b []byte) (int, error) {
	if c.body.Len()+len(b) > maxAIReadBytes {
		c.over = true
		return 0, errAIReadTooLarge
	}
	return c.body.Write(b)
}

// getRoutes lists the GET route patterns under /api/v1 the assistant may
// read, once: an extension route only when it is marked AIReadable.
func (a *apiHandlers) getRoutes() []string {
	a.walkRoutes()
	if a.dynamic == nil {
		return a.routes
	}
	extra := a.dynamic.aiRoutes()
	if len(extra) == 0 {
		return a.routes
	}
	out := append(slices.Clone(a.routes), extra...)
	sort.Strings(out)
	return out
}

// aiDenied reports whether pattern is an extension GET route the assistant
// may not read.
func (a *apiHandlers) aiDenied(pattern string) bool {
	a.walkRoutes()
	return a.unreadable[pattern]
}

func (a *apiHandlers) walkRoutes() {
	a.routesOnce.Do(func() {
		if a.mux == nil {
			return
		}
		a.unreadable = map[string]bool{}
		_ = chi.Walk(a.mux, func(method, route string, h http.Handler, _ ...func(http.Handler) http.Handler) error {
			if method != http.MethodGet || !strings.HasPrefix(route, "/api/v1/") {
				return nil
			}
			if ep, ok := h.(*extensionEndpoint); ok && !ep.spec.AIReadable {
				a.unreadable[route] = true
				return nil
			}
			if _, ok := h.(*dynamicEndpoint); ok {
				// Listed route by route (getRoutes); the endpoint refuses
				// the assistant's read of a route not marked ai_readable.
				return nil
			}
			a.routes = append(a.routes, route)
			return nil
		})
		sort.Strings(a.routes)
	})
}

// routesState is apiHandlers' cached route list and the extension routes
// left out of it.
type routesState struct {
	routesOnce sync.Once
	routes     []string
	// dynamic serves the plugin routes (dynamic_extension.go); nil when
	// the server mounts none.
	dynamic    *dynamicEndpoint
	unreadable map[string]bool
}
