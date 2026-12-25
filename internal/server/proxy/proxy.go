// Package proxy is the data plane: it reverse-proxies OpenAI-compatible /v1
// requests to the right inference instance. It parses the model name from the
// request body, resolves an active deployment → running instance → node, and
// forwards the request through a hub tunnel to the instance's local port.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/tracecontext"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// dataLaneUnavailableRetryAfterSeconds is the Retry-After hint sent with the
// 503 a client gets when a tunnel open failed because the node's data lane
// was detached and did not reattach within the hub's own wait budget
// (plane.ErrDataLaneUnavailable). That wait already covered the common case, so
// a client that retries needs only a short pause, not the hub's full budget
// again.
const dataLaneUnavailableRetryAfterSeconds = 2

// Tunneler opens a data-plane connection to a node's agent. ctx bounds a
// detached data lane's wait for reattachment; the proxy passes the request's
// (or dial's) context so a client disconnect or deadline aborts the wait
// rather than outliving it.
type Tunneler interface {
	OpenTunnel(ctx context.Context, nodeUUID, dst string) (net.Conn, error)
	Online(nodeUUID string) bool
	// Reconnecting reports a node whose agent has no session at this moment
	// but is one OpenTunnel waits for: seen recently, so its next session is
	// expected within the tunnel budget. It may read the node's row.
	Reconnecting(nodeUUID string) bool
}

// routable is the node test a pick among candidates uses. It is a connected
// node, and — for a plain deployment (waitReconnecting) none of whose
// candidates is on a connected node — also a node whose agent is
// reconnecting: the request then rides OpenTunnel's bounded wait instead of
// being refused as offline. A replica on a connected node is always
// preferred, and Reconnecting is never asked while one exists.
//
// Reconnecting may read the node's row, and the balancer calls the test while
// it holds its lock, which every pick and every release of the gateway takes.
// So each distinct node is asked here, before the pick, and the test the
// balancer gets only reads those answers.
func (p *Proxy) routable(candidates []candidate, waitReconnecting bool) func(string) bool {
	if !waitReconnecting {
		return p.hub.Online
	}
	for _, c := range candidates {
		if p.hub.Online(c.nodeUUID) {
			return p.hub.Online
		}
	}
	reconnecting := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if _, asked := reconnecting[c.nodeUUID]; !asked {
			reconnecting[c.nodeUUID] = p.hub.Reconnecting(c.nodeUUID)
		}
	}
	return func(nodeUUID string) bool { return p.hub.Online(nodeUUID) || reconnecting[nodeUUID] }
}

// Proxy serves /v1/*.
type Proxy struct {
	// recorder keeps raw exchanges during a debug session (capture.go).
	recorder RequestRecorder
	// store is where the gateway reads its rows and writes its reports
	// (plane.Source); nil serves nothing.
	store        plane.Source
	hub          Tunneler
	log          *slog.Logger
	rp           *httputil.ReverseProxy
	maxBodyBytes int64
	// acct is proxy request accounting (accounting.go). A nil *Accountant is
	// valid and every method on it no-ops, so a Proxy built without
	// SetAccountant behaves exactly as it did before accounting existed.
	acct *Accountant
	// priority is the snapshot of request priority classes (priority.go).
	priority *priorityClasses
	routes   *routeTable
	// avoid is the instances an agent upgrade prefers other replicas over
	// (avoid.go).
	avoid      avoidSet
	serving    *servingDialer
	balancer   *balancer
	load       *engineLoad
	bufferPool *bufferPool
	handoffs   handoffs
	// bootstrap caches prefill instances' engine ids (pd_bootstrap.go).
	bootstrap bootstrapEngines
	// transport is the tunnel or serving-path transport under the retry
	// layer; the PD prefill stage sends its own requests over it.
	transport http.RoundTripper
	// live is the in-flight table (inflight.go); sink, when set, receives
	// each forwarded request's record as its reply ends (ADR 0042).
	live  liveTable
	guard *instanceGuard
	// modalities caches the models' declared input modalities.
	modalities *modelModalities
	// hold keeps requests for deployments the platform put to sleep while
	// they wake.
	hold *wakeHold
	sink func(uxrecord.Request)
	// sampleRoot decides whether a trace the gateway starts is sampled
	// (request_identity.go); nil samples none.
	sampleRoot func(tracecontext.TraceID) bool
	// openAccess caches the security switch that lets /v1 accept a request
	// with no API key (open_access.go); the zero value reads as closed.
	openAccess inferenceOpenAccessCache
	// keyCheckLog rate-limits the log of keys the store could not check
	// (key_check.go).
	keyCheckLog keyCheckLog
}

// SetRequestSink wires where each forwarded request's record goes. It must
// not block: it runs on the request's goroutine as the reply ends. Call it
// at most once, before the Proxy serves traffic.
func (p *Proxy) SetRequestSink(sink func(uxrecord.Request)) {
	p.sink = sink
}

// SetAccountant wires proxy request accounting. It is safe to call at most
// once, before the Proxy starts serving traffic; app assembly owns starting
// the Accountant's own flush loop (Accountant.Run) with the app's lifetime
// context.
func (p *Proxy) SetAccountant(a *Accountant) {
	p.acct = a
}

// Start resumes route-table refreshes after an App restart, and holds
// requests for a wake again after StopHolding. New already starts the table,
// so this is idempotent for the normal first run.
func (p *Proxy) Start() {
	if p != nil && p.routes != nil {
		p.routes.start()
	}
	if p != nil && p.hold != nil {
		p.hold.resume()
	}
}

// Close releases the route-table subscription and refresh goroutine.
func (p *Proxy) Close() {
	if p != nil && p.routes != nil {
		p.routes.close()
	}
}

// ObserveEngineMetrics is the proxy side of the hub metrics tee. It keeps
// only the two routing gauges and never blocks the hub ingest path.
func (p *Proxy) ObserveEngineMetrics(samples []proto.MetricSample) {
	if p != nil && p.load != nil {
		p.load.observe(samples)
	}
}

type ctxKey int

const targetKey ctxKey = 0
const attemptKey ctxKey = 1

// target identifies the selected instance's node + local port.
type target struct {
	nodeUUID  string
	port      int
	modelName string
	// engineKey is the key the target instance's engine demands as a bearer
	// token, "" for none (candidate.engineKey).
	engineKey string
	// publicName is the model name the client asked for, which a reply
	// gets back when the engine was asked for another (model_reply.go).
	publicName   string
	instanceUUID string
	lease        *lease
	candidates   []candidate
	attempt      *routeAttempt
	// pd is set when the target is a PD deployment's decode instance; the
	// prefill stage runs before the request reaches it. affinity is the
	// request's prefix key, which picks the prefill instance.
	pd       *pdRoute
	affinity string
	// firstByte runs when the upstream's first byte reaches the client.
	firstByte func()
	// stage is a PD request's prefill stage (pd_stage.go) and live its
	// in-flight entry, made when the stage began; both nil otherwise.
	stage *pdStage
	live  *liveRequest
	// upstreamPath, when set, is the engine path the request goes to in
	// place of its own (an auxiliary route, auxiliary.go).
	upstreamPath string
	// upstreamRawPath is upstreamPath escaped as the client escaped it,
	// when a declared route could keep that (inferenceapi.RouteMatch).
	upstreamRawPath string
	// opaque marks a request on a declared route (custom_route.go): its
	// body and reply pass through unread.
	opaque bool
}

// Networks tells the gateway which nodes serve over a serving network of their
// own; the app wires internal/server/network's Service in.
type Networks interface {
	ServingEndpoints() (map[string]network.ServingEndpoint, error)
}

// New builds a Proxy. maxBodyBytes caps the request body spooled to disk before
// routing; a non-positive value falls back to DefaultMaxBodyBytes.
func New(st plane.Source, networks Networks, hub Tunneler, log *slog.Logger, maxBodyBytes int64) *Proxy {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	p := &Proxy{store: st, hub: hub, log: log, maxBodyBytes: maxBodyBytes}
	p.load = newEngineLoad()
	p.balancer = newBalancer(p.load)
	p.routes = newRouteTable(st, networks, hub, log)
	p.priority = &priorityClasses{store: st}
	p.serving = newServingDialer(log, func(nodeUUID string, status plane.ServingForwardStatus) {
		if st == nil {
			return
		}
		if err := st.SetNodeServingForward(nodeUUID, status); err != nil {
			log.Warn("record serving forward status", "node", nodeUUID, "err", err)
		}
	})
	p.guard = &instanceGuard{store: st}
	p.modalities = &modelModalities{store: st}
	p.hold = newWakeHold()
	p.routes.setOnRebuild(func(active map[string]bool) {
		p.hold.signal()
		p.balancer.gc(active)
		p.guard.checkMissing(active)
	})
	p.routes.setOnInstanceChange(p.guard.check)
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			t, ok := ctx.Value(targetKey).(target)
			if !ok {
				return nil, errors.New("proxy: no target in context")
			}
			if a, ok := ctx.Value(attemptKey).(*routeAttempt); ok && a != nil && a.current != nil {
				t.nodeUUID = a.current.c.nodeUUID
				t.port = a.current.c.port
			}
			instanceUUID := t.instanceUUID
			if a, ok := ctx.Value(attemptKey).(*routeAttempt); ok && a != nil && a.current != nil {
				instanceUUID = a.current.c.instanceUUID
			}
			// A node with a serving network serves over it only; the agent
			// tunnel is the path of nodes without one.
			if ep, ok := p.routes.servingEndpoint(t.nodeUUID); ok && instanceUUID != "" {
				conn, err := p.serving.open(ctx, ep, t.nodeUUID, instanceUUID)
				if err != nil {
					return nil, &tunnelOpenError{err: err}
				}
				return p.acct.countServing(conn, t.nodeUUID), nil
			}
			conn, err := p.hub.OpenTunnel(ctx, t.nodeUUID, fmt.Sprintf("127.0.0.1:%d", t.port))
			if err != nil {
				return nil, &tunnelOpenError{err: err}
			}
			return p.acct.countServing(conn, t.nodeUUID), nil
		},
		// The tunnel is already a single logical connection; keep it simple.
		DisableKeepAlives: true,
	}
	p.transport = &engineAuthTransport{base: transport}
	p.rp = &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			t := r.Context().Value(targetKey).(target)
			r.URL.Scheme = "http"
			r.URL.Host = fmt.Sprintf("127.0.0.1:%d", t.port)
			r.Host = r.URL.Host
			if t.upstreamPath != "" {
				r.URL.Path, r.URL.RawPath = t.upstreamPath, t.upstreamRawPath
			}
			stripBrowserContext(r.Header)
			setTraceHeaders(r.Context(), r.Header)
		},
		FlushInterval: -1,
		Transport:     &retryTransport{base: p.transport, balancer: p.balancer, hub: p.hub, awake: p.awake, guard: p.guard, maxBody: maxBodyBytes},
		BufferPool:    nil,
		// ModifyResponse runs after the upstream status/headers arrive but before
		// the body is copied. It records the declared framing and wraps the body
		// so a mid-copy failure (tunnel/yamux death after headers) is logged with
		// the request id, declared length, copied bytes and the copy error — the
		// gap ErrorHandler cannot cover because it only fires before headers.
		ModifyResponse: func(resp *http.Response) error {
			ob, _ := resp.Request.Context().Value(obsKey).(*copyObservation)
			if ob != nil {
				ob.status, ob.declaredLen = resp.StatusCode, resp.ContentLength
			}
			// A declared route's reply is the service's own, errors
			// included: it passes through unread (custom_route.go).
			opaque := opaqueRequest(resp.Request.Context())
			if !opaque {
				if err := boundUpstreamError(resp); err != nil {
					return err
				}
			}
			if !opaque {
				wrapRealtimeModel(resp, engineNameFor(resp.Request.Context()), publicNameFor(resp.Request.Context()))
			}
			if !opaque && resp.StatusCode != http.StatusSwitchingProtocols && wrapReplyModel(resp, engineNameFor(resp.Request.Context()), publicNameFor(resp.Request.Context())) && ob != nil {
				ob.declaredLen = -1
			}
			if ob == nil {
				return nil
			}
			// A 101 upgrade hands the raw connection to handleUpgradeResponse,
			// which type-asserts the body to io.ReadWriteCloser. Never wrap it,
			// or WebSocket/h2c upgrades break. There is no later hook for an
			// upgraded connection's true close, so finish (and the accounting
			// dispatch it closes out) fires now, at handshake time: duration and
			// in-flight for an upgraded request only ever cover the handshake,
			// never the live session.
			if resp.StatusCode == http.StatusSwitchingProtocols {
				ob.finish(nil)
				return nil
			}
			ob.firstByte = time.Now()
			ob.response = newResponseObserver(ob.path, resp.StatusCode, resp.Header, ob.started)
			if ob.response != nil {
				ob.response.reading, ob.response.live = ob.reading, ob.live
			}
			// A PD reply reports the prefill instance's cache figure, to the
			// client and to the observer alike (cached_rewrite.go).
			if ob.response != nil && ob.pdCachedKnown && len(ob.response.shape.Cached) > 0 {
				cached := ob.response.shape.Cached
				resp.Body = newCachedRewriter(resp.Body, cached[len(cached)-1], ob.pdCached)
			}
			if ob.capture != nil {
				ob.capture.event(map[string]any{"t": "response", "status": resp.StatusCode, "headers": capturedHeaders(resp.Header)})
				resp.Body = &captureBody{ReadCloser: resp.Body, capture: ob.capture}
			}
			counted := &countingBody{inner: resp.Body, obs: ob}
			resp.Body = counted
			// The observer reads the reply as the engine sent it (but for the
			// PD cache figure above); the client gets it without the usage event the gateway's own request for
			// usage added (usage_strip.go).
			if ob.injected && ob.response != nil && ob.response.stream {
				resp.Body = newUsageStripper(counted)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			attrs := []any{"request_id", requestID(r), "method", r.Method, "path", r.URL.Path}
			if ob, ok := r.Context().Value(obsKey).(*copyObservation); ok && ob != nil {
				attrs = append(attrs, ob.targetAttrs()...)
			}
			attrs = append(attrs, "err", err)
			if cause := messages.Cause(err); cause != nil {
				// A cluster answer's text is fixed; what the database or
				// the network said is logged here, never sent.
				attrs = append(attrs, "cause", cause)
			}
			p.log.Warn("proxy upstream error", attrs...)
			// A detached data lane that did not reattach within the hub's wait
			// budget is a distinct, retryable condition, not a dead upstream: the
			// node is online and the tunnel will likely open on the very next
			// attempt once the agent's lane reconnects. Report it as 503 with a
			// short Retry-After instead of the generic 502; the retry transport
			// (which already treats every tunnelOpenError as retryable) still gets
			// first chance to switch to another instance when one exists.
			// A refusal (nothing ran) answers with its own code and wait.
			var clusterRefusal *messages.Refusal
			isRefusal := errors.As(err, &clusterRefusal)
			code := upstreamErrorCode(err)
			if probe := probeFrom(r.Context()); probe != nil && code == ErrorDataLaneUnavailable {
				probe.dataLaneUnavailable = true
			}
			status := gatewayErrors[code].status
			if isRefusal {
				status = http.StatusServiceUnavailable
			} else if status == http.StatusServiceUnavailable {
				params := map[string]any{"detail": err.Error()}
				clusterRefusal = messages.Retryable(
					code,
					dataLaneUnavailableRetryAfterSeconds*time.Second,
					params,
					renderGatewayMessage(gatewayErrors[code].template, params),
				).Because(upstreamRefusalReason(code))
				isRefusal = true
			}
			// RoundTrip failed before any response arrived (e.g. the tunnel
			// dial itself failed), so ModifyResponse never ran and the normal
			// countingBody-close accounting hook never fires. Close out the
			// dispatch here instead, classified as the status the client is about
			// to receive.
			if ob, ok := r.Context().Value(obsKey).(*copyObservation); ok && ob != nil {
				ob.status = status
				ob.upstreamFailed = true
				ob.clientGone = r.Context().Err() != nil || errors.Is(err, context.Canceled)
				ob.finish(err)
			}
			if isRefusal {
				writeClusterRefusal(w, r, clusterRefusal)
				return
			}
			writeAPIError(w, r, code, map[string]any{"detail": err.Error()})
		},
	}
	p.bufferPool = newBufferPool()
	p.rp.BufferPool = p.bufferPool
	return p
}

// Handler returns the /v1 handler with API-key auth.
func (p *Proxy) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, identity, ok := p.authenticate(w, r)
		if !ok {
			return
		}
		r = r.WithContext(withPriorityBinding(withKeyScope(uxrecord.WithCaller(r.Context(), caller), identity), identity.Priority))
		r.Header.Del(instanceHeader) // pinning is an internal-entry feature
		// Only an administrator's console entry may say it runs an
		// evaluation; an API caller's claim goes no further.
		r.Header.Del(loadgen.BenchmarkRunHeader)
		p.serveAuthenticated(w, r)
	}
}

// AuthenticatedHandler serves a request whose caller has already passed
// management authentication. It is only intended for a JWT-protected internal
// route such as the playground; public /v1 must continue to use Handler.
func (p *Proxy) AuthenticatedHandler() http.HandlerFunc {
	return p.serveAuthenticated
}

func (p *Proxy) serveAuthenticated(w http.ResponseWriter, r *http.Request) {
	// Only a generation can be refused for being busy (busy_reject.go).
	declared := takeBusyDeclaration(r)
	r, ok := p.decidePriority(w, r)
	if !ok {
		return
	}
	// A deployment's own address names the model in its path.
	addressed := ""
	if strings.HasPrefix(r.URL.Path, inferenceapi.ServePrefix) {
		var handled bool
		var cleanupAddressed func()
		r, addressed, cleanupAddressed, handled = p.openServeAddress(w, r)
		defer cleanupAddressed()
		if handled {
			return
		}
	}
	if route, ok := inferenceapi.AuxiliaryRouteFor(r.URL.Path); ok {
		p.serveAuxiliary(w, r, route, addressed)
		return
	}
	modelName, cleanup, err := addressed, func() {}, error(nil)
	if addressed == "" {
		modelName, cleanup, err = extractModel(r, p.maxBodyBytes)
	}
	defer cleanup()
	if err != nil {
		writeRefusal(w, r, requestRefusal(err))
		return
	}
	if modelName == "" {
		writeAPIError(w, r, ErrorModelRequired, nil)
		return
	}
	if declared {
		r = r.WithContext(withBusyDeclaration(r.Context(), true))
	}
	p.serveModel(w, r, modelName)
}

func (p *Proxy) serveModel(w http.ResponseWriter, r *http.Request, modelName string) {
	affinity := p.affinityKey(modelName, r)
	dep, tgt, rejection, asleep := p.selectForRequest(r.Context(), modelName, affinity)
	if rejection != nil && asleep {
		dep, tgt, rejection, asleep = p.holdForWake(r.Context(), w, modelName, affinity, dep)
	}
	if rejection != nil {
		p.answerRefusal(w, r, deploymentIDOrZero(dep), rejection, asleep)
		return
	}
	p.serveResolved(w, r, modelName, affinity, dep, tgt)
}

// serveSelectedTarget dispatches to the resolved target, rewriting the
// request body's model field first when the deployment serves under an
// internal name different from the one the client asked for. A rewrite
// failure never reaches Dispatch, so it is accounted as an immediate
// completion for the deployment it was resolved to.
func (p *Proxy) serveSelectedTarget(w http.ResponseWriter, r *http.Request, publicName string, tgt target, deploymentID uint) {
	r, _ = p.identify(r, publicName)
	tgt.publicName = publicName
	fail := func(err error) {
		p.releaseTarget(tgt)
		rejection := requestRefusal(err)
		p.acctFor(r.Context()).RecordImmediate(deploymentID, rejection.status(), false)
		writeRefusal(w, r, rejection)
	}
	if p.rejectChatInput(w, r, tgt, deploymentID) {
		return
	}
	if tgt.modelName != "" && tgt.modelName != publicName {
		cleanup, err := rewriteModel(r, tgt.modelName, p.maxBodyBytes)
		defer cleanup()
		if err != nil {
			fail(err)
			return
		}
	}
	r, cleanupOwned, ok := p.ownGatewayFields(w, r, tgt, deploymentID, fail)
	defer cleanupOwned()
	if !ok {
		return
	}
	proceed, cleanupPD := p.servePrefillStage(w, r, &tgt, deploymentID)
	defer cleanupPD()
	if !proceed {
		if tgt.live != nil {
			p.live.remove(tgt.live)
		}
		return
	}
	p.serveTarget(w, r, tgt, deploymentID)
}

// authenticate checks the platform API key and names the caller: the key
// and its owner, received now. A request without a key is refused unless an
// administrator turned open access on (open_access.go), in which case the
// caller is anonymous. A missing or invalid key is answered 401, the key of
// a disabled tenant 403 TENANT_DISABLED, of a disabled account 403
// USER_DISABLED, and a key the store could not check 503 with Retry-After.
func (p *Proxy) authenticate(w http.ResponseWriter, r *http.Request) (uxrecord.Caller, plane.APIKeyIdentity, bool) {
	caller, identity, err := p.identifyKey(r)
	switch {
	case err == nil:
		return caller, identity, true
	case errors.Is(err, plane.ErrTenantDisabled):
		writeAPIError(w, r, ErrorTenantDisabled, nil)
	case errors.Is(err, plane.ErrUserDisabled):
		writeAPIError(w, r, ErrorUserDisabled, nil)
	case errors.Is(err, plane.ErrInvalidAPIKey):
		writeAPIError(w, r, ErrorInvalidAPIKey, nil)
	default:
		w.Header().Set("Retry-After", strconv.Itoa(keyCheckRetryAfterSeconds))
		writeAPIError(w, r, ErrorServiceUnavailable, nil)
	}
	return caller, plane.APIKeyIdentity{}, false
}
