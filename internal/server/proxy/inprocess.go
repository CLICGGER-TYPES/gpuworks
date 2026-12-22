package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

// The server's own requests that act for a user rather than for the platform
// (the Batch API, internal/server/batch) take the path a client's request
// takes, with no connection in between: the model is looked up, a request for
// a deployment put to sleep is held while it wakes, and the request is
// routed, retried across replicas, counted and recorded, so it is the
// deployment's traffic, unlike a probe (probe.go).

// MaxInProcessReply is the largest response Do keeps.
const MaxInProcessReply = 16 << 20

// inProcessReplyLimit is MaxInProcessReply; a test lowers it.
var inProcessReplyLimit = MaxInProcessReply

// InProcessReply is what an in-process request came to.
type InProcessReply struct {
	// Status is the response's status, 0 when none came.
	Status int
	// RequestID is the gateway's id of the request.
	RequestID string
	Body      []byte
	// RetryAfter is the delay the response asked for.
	RetryAfter time.Duration
	// TooLarge: the response was longer than MaxInProcessReply, so Body is cut.
	TooLarge bool
	// Err is the context's error when ctx ended before the response did.
	Err error
}

// Identify names the caller of a request from its API key, as the /v1 entry
// does: a key is required unless an administrator turned open access on.
// The error is store.ErrInvalidAPIKey when the key is missing or invalid (and
// also store.ErrUserDisabled when the key is valid but its account is
// disabled), and another error when the key could not be checked (send the
// request again).
func (p *Proxy) Identify(r *http.Request) (uxrecord.Caller, error) {
	caller, _, err := p.identifyKey(r)
	return caller, err
}

// IdentifyKey is Identify that also returns the key's identity: its owner's
// role and tenant, which the /v1 batch routes check their actions with.
func (p *Proxy) IdentifyKey(r *http.Request) (uxrecord.Caller, plane.APIKeyIdentity, error) {
	return p.identifyKey(r)
}

// identifyKey is Identify that also returns the key's identity, whose scope
// limits the deployments the request may reach.
//
// A presented key is always verified, even when open access is on: open access
// answers "may a request arrive without a key", not "is every key accepted".
// A request without a key is refused unless an administrator explicitly opened
// the gateway, and an unreadable setting counts as closed. A key the store
// could not check is logged here, rate-limited, since the client is only told
// to retry.
func (p *Proxy) identifyKey(r *http.Request) (uxrecord.Caller, plane.APIKeyIdentity, error) {
	caller := uxrecord.Caller{Source: uxrecord.SourceAPI, ReceivedMS: time.Now().UnixMilli()}
	key := auth.BearerToken(r.Header.Get("Authorization"))
	if key == "" {
		if !p.inferenceOpenAccess() {
			return caller, plane.APIKeyIdentity{}, plane.ErrInvalidAPIKey
		}
		return caller, plane.APIKeyIdentity{}, nil
	}
	identity, err := p.store.ResolveAPIKey(key)
	if err != nil {
		if !errors.Is(err, plane.ErrInvalidAPIKey) {
			p.keyCheckLog.failed(p.log, r, err)
		}
		return caller, plane.APIKeyIdentity{}, err
	}
	caller.APIKeyID, caller.UserID, caller.TenantID = identity.KeyID, identity.UserID, identity.TenantID
	return caller, identity, nil
}

// DoOption adjusts an in-process request.
type DoOption func(*http.Request)

// WithPriorityClass names the class the request asks for, as a client's
// X-GPUWorks-Priority-Class header does; the caller's Source decides what
// the name may do (a batch's request runs at it).
func WithPriorityClass(name string) DoOption {
	return func(r *http.Request) {
		if name != "" {
			r.Header.Set(priorityClassHeader, name)
		}
	}
}

// Do posts body to path (a /v1 path) as caller's request and returns the
// response; the caller's Source says which entry the request stands for
// (a batch's, say). ctx bounds it, the wake hold included.
func (p *Proxy) Do(ctx context.Context, caller uxrecord.Caller, path string, body []byte, opts ...DoOption) InProcessReply {
	caller.ReceivedMS = time.Now().UnixMilli()
	reqCtx := uxrecord.WithCaller(ctx, caller)
	if caller.APIKeyID != 0 {
		// The key's scope now, not when the batch was created: an edit
		// applies to the requests still to send.
		identity, err := p.store.APIKeyScopeByID(caller.APIKeyID)
		if err != nil {
			return InProcessReply{Err: fmt.Errorf("read the API key's scope: %w", err)}
		}
		// The request is routed in the key's tenant, which is the batch's.
		caller.TenantID = identity.TenantID
		reqCtx = withKeyScope(uxrecord.WithCaller(ctx, caller), identity)
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, path, bytes.NewReader(body))
	if err != nil {
		return InProcessReply{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	for _, opt := range opts {
		opt(req)
	}
	w := &replyWriter{header: http.Header{}, limit: inProcessReplyLimit}
	p.serveAuthenticated(w, req)
	out := InProcessReply{Status: w.status, Body: w.body.Bytes(), TooLarge: w.tooLarge, RequestID: w.header.Get("X-Request-ID")}
	if out.Status == 0 && w.wrote {
		out.Status = http.StatusOK
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(w.header.Get("Retry-After"))); err == nil && secs > 0 {
		out.RetryAfter = time.Duration(secs) * time.Second
	}
	if ctx.Err() != nil {
		out.Err = ctx.Err()
	}
	return out
}

var errReplyTooLarge = errors.New("response too large")

// replyWriter keeps a response in memory up to a limit.
type replyWriter struct {
	header   http.Header
	status   int
	wrote    bool
	body     bytes.Buffer
	limit    int
	tooLarge bool
}

func (w *replyWriter) Header() http.Header { return w.header }

func (w *replyWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *replyWriter) Write(b []byte) (int, error) {
	w.wrote = true
	if w.tooLarge {
		return 0, errReplyTooLarge
	}
	if w.body.Len()+len(b) > w.limit {
		w.tooLarge = true
		return 0, errReplyTooLarge
	}
	return w.body.Write(b)
}

func (w *replyWriter) Flush() {}
