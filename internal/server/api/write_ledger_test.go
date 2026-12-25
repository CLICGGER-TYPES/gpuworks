package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

var (
	_ http.Flusher  = (*requestScope)(nil)
	_ http.Hijacker = (*requestScope)(nil)
)

// ledgerRefusal is the refusal the rewrite tests answer with: a closed
// member's, retryable, with its diagnostic reason.
func ledgerRefusal() *messages.Refusal {
	return messages.Retryable(messages.ErrorClusterMemberNotReady, 2*time.Second, nil, "this control-plane member is not serving yet").Because("business_writes_closed")
}

// refusalAnswer is a refusal's answer as it reaches the client: 503, its
// code, Retry-After and the refusal header.
const refusalAnswer = `{"code":"CLUSTER_MEMBER_NOT_READY","error":"this control-plane member is not serving yet","retry":true}` + "\n"

// outcomeUnknownAnswer is what the same refusal becomes once the request may
// have changed something before it (ADR 0147 decision 3 B).
const outcomeUnknownAnswer = `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (CLUSTER_MEMBER_NOT_READY); read the result back before doing it again","params":{"refused_code":"CLUSTER_MEMBER_NOT_READY"}}` + "\n"

// serveLedgerRoute answers one request on route (method and pattern, as the
// route tables name it) whose handler runs before and then fails with err,
// the way the router does: the scope outside, the ledger where the
// handler begins.
func serveLedgerRoute(method, pattern string, before func(r *http.Request), err error) *httptest.ResponseRecorder {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if before != nil {
			before(r)
		}
		writeErr(w, http.StatusInternalServerError, err)
	})
	rec := httptest.NewRecorder()
	answerScope(openLedger(method, pattern, handler)).ServeHTTP(rec, httptest.NewRequest(method, "/", nil))
	return rec
}

func assertAnswer(t *testing.T, name string, rec *httptest.ResponseRecorder, status int, body, retryAfter, refusalHeader string) {
	t.Helper()
	if rec.Code != status || rec.Body.String() != body {
		t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, status, body)
	}
	if got := rec.Header().Get("Retry-After"); got != retryAfter {
		t.Errorf("%s: Retry-After %q, want %q", name, got, retryAfter)
	}
	if got := rec.Header().Get(proto.RefusalHeader); got != refusalHeader {
		t.Errorf("%s: refusal header %q, want %q", name, got, refusalHeader)
	}
}

// A refusal stays a 503 "nothing ran here" only when nothing may have run:
// it was made before the handler; or the ledger is empty and the route is a
// read route or ledger-complete; or the ledger is empty and the route
// registers that code as a refusal before work. Anywhere else it is 500
// CLUSTER_WRITE_OUTCOME_UNKNOWN with refused_code, no Retry-After and no
// refusal header. Not by HTTP method (ADR 0147 decision 3 B).
func TestARefusalStandsOnlyWhenNothingMayHaveRun(t *testing.T) {
	refusal := ledgerRefusal()

	// Before the handler: no ledger was open, whatever the route.
	rec := httptest.NewRecorder()
	answerScope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusInternalServerError, refusal)
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
	assertAnswer(t, "before the handler", rec, http.StatusServiceUnavailable, refusalAnswer, "2", "business_writes_closed")

	// In front of the router (WriteError): no scope at all, and nothing
	// behind the router ran.
	rec = httptest.NewRecorder()
	WriteError(rec, http.StatusInternalServerError, refusal)
	assertAnswer(t, "in front of the router", rec, http.StatusServiceUnavailable, refusalAnswer, "2", "business_writes_closed")

	// writeErr on a writer no router placed (a router built without
	// answerScope): nothing says the request did not run, so the refusal
	// fails closed.
	rec = httptest.NewRecorder()
	writeErr(rec, http.StatusServiceUnavailable, refusal)
	assertAnswer(t, "no scope", rec, http.StatusInternalServerError, outcomeUnknownAnswer, "", "")

	// A read route, a ledger-complete route: an empty ledger proves it.
	for _, route := range [][2]string{{http.MethodGet, "/api/v1/settings"}, {http.MethodPost, "/api/v1/evaluate"}, {http.MethodDelete, "/api/v1/deployments/{id}"}, {http.MethodPost, "/api/v1/benchmarks"}} {
		rec = serveLedgerRoute(route[0], route[1], nil, refusal)
		assertAnswer(t, route[0]+" "+route[1]+" with an empty ledger", rec, http.StatusServiceUnavailable, refusalAnswer, "2", "business_writes_closed")
	}

	// A route in neither table, even a GET: its empty ledger proves nothing.
	for _, route := range [][2]string{{http.MethodGet, "/api/v1/storages/settings"}, {http.MethodPost, "/api/v1/nodes/{uuid}/doctor"}} {
		rec = serveLedgerRoute(route[0], route[1], nil, refusal)
		assertAnswer(t, route[0]+" "+route[1], rec, http.StatusInternalServerError, outcomeUnknownAnswer, "", "")
	}

	// Something was marked before the refusal: even a read route's or a
	// ledger-complete route's answer is unknown.
	for _, kind := range []rpccontext.Send{rpccontext.CommitSend, rpccontext.RPCSend, rpccontext.CallSend} {
		for _, route := range [][2]string{{http.MethodGet, "/api/v1/settings"}, {http.MethodDelete, "/api/v1/deployments/{id}"}} {
			rec = serveLedgerRoute(route[0], route[1], func(r *http.Request) { rpccontext.Mark(r.Context(), kind) }, refusal)
			assertAnswer(t, route[0]+" "+route[1]+" after a "+kind.String(), rec, http.StatusInternalServerError, outcomeUnknownAnswer, "", "")
		}
	}

	// A wrapped refusal is still one: it is found, and rewritten.
	rec = serveLedgerRoute(http.MethodPost, "/api/v1/nodes/{uuid}/doctor", nil, messages.WrapProductError(ErrorNodeRPCUnavailable, "wrapped", nil, refusal))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("a wrapped refusal on a route in neither table: %d %s", rec.Code, rec.Body)
	}
}

// The (route, code) registry: on a registered route, with an empty ledger,
// only the registered code stands; another code, or the same code after a
// mark, is an unknown outcome (ADR 0147 decision 2).
func TestARegisteredRefusalBeforeWorkStandsOnlyForItsCode(t *testing.T) {
	const route = "POST /api/v1/nodes/{uuid}/doctor"
	refusalsBeforeWork[route] = map[string]bool{messages.ErrorClusterMemberNotReady: true}
	t.Cleanup(func() { delete(refusalsBeforeWork, route) })

	rec := serveLedgerRoute(http.MethodPost, "/api/v1/nodes/{uuid}/doctor", nil, ledgerRefusal())
	assertAnswer(t, "the registered code", rec, http.StatusServiceUnavailable, refusalAnswer, "2", "business_writes_closed")

	other := messages.Persistent("CLUSTER_SOMETHING_ELSE", nil, "another refusal")
	rec = serveLedgerRoute(http.MethodPost, "/api/v1/nodes/{uuid}/doctor", nil, other)
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (CLUSTER_SOMETHING_ELSE); read the result back before doing it again","params":{"refused_code":"CLUSTER_SOMETHING_ELSE"}}`+"\n" {
		t.Errorf("another code on a registered route: %d %s", rec.Code, rec.Body)
	}

	rec = serveLedgerRoute(http.MethodPost, "/api/v1/nodes/{uuid}/doctor", func(r *http.Request) { rpccontext.Mark(r.Context(), rpccontext.RPCSend) }, ledgerRefusal())
	assertAnswer(t, "the registered code after a mark", rec, http.StatusInternalServerError, outcomeUnknownAnswer, "", "")
}

// A request the server makes to itself while serving another (the
// assistant's tool calls) keeps the outer request's ledger: a send the
// inner one made is in the outer one's answer.
func TestAnInnerRequestAnswersWithTheOuterLedger(t *testing.T) {
	ctx, outer, end := rpccontext.OpenLedger(context.Background())
	defer end()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rpccontext.Mark(r.Context(), rpccontext.CallSend)
		writeErr(w, http.StatusInternalServerError, ledgerRefusal())
	})
	rec := httptest.NewRecorder()
	answerScope(openLedger(http.MethodGet, "/api/v1/settings", handler)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	if outer.Marks(rpccontext.CallSend) != 1 {
		t.Fatal("the inner request's send is not on the outer ledger")
	}
	assertAnswer(t, "inner request", rec, http.StatusInternalServerError, outcomeUnknownAnswer, "", "")
}

// headerWatch records whether anything was answered.
type headerWatch struct {
	http.ResponseWriter
	answered bool
}

func (w *headerWatch) WriteHeader(code int) { w.answered = true; w.ResponseWriter.WriteHeader(code) }
func (w *headerWatch) Write(b []byte) (int, error) {
	w.answered = true
	return w.ResponseWriter.Write(b)
}
func (w *headerWatch) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// A client that went away gets nothing: no code, no refusal, no body, and
// no product error noted (ADR 0147 decision 3 B). A deadline is not the
// client leaving and is answered as before.
func TestAClientThatLeftIsAnsweredNothing(t *testing.T) {
	for _, err := range []error{ledgerRefusal(), context.Canceled, messages.NewProductError(messages.ErrorClusterWriteOutcomeUnknown, "unknown", nil)} {
		ctx, cancel := context.WithCancel(context.Background())
		watch := &headerWatch{ResponseWriter: httptest.NewRecorder()}
		noted := &productErrorRecorder{ResponseWriter: watch}
		answerScope(openLedger(http.MethodPost, "/api/v1/benchmarks", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			writeErr(w, http.StatusInternalServerError, err)
		}))).ServeHTTP(noted, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx))
		if watch.answered || noted.code != "" {
			t.Errorf("%v: a client that left was answered (noted %q)", err, noted.code)
		}
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	rec := httptest.NewRecorder()
	answerScope(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusGatewayTimeout, context.DeadlineExceeded)
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("a passed deadline: %d %s", rec.Code, rec.Body)
	}
}

// net/http cancels a request's context on every connection read error, the
// server's own read deadline included: a refused upload whose drain the
// server ended itself (finishRejectedBatchUpload) still answers its refusal
// to the client that stayed (TestBatchUploadRefusals in app holds the same
// over a real socket). Only the server ending the read lifts it: the same
// canceled context without the note is still a client that left.
func TestARequestWhoseReadTheServerEndedIsStillAnswered(t *testing.T) {
	for _, ended := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		watch := &headerWatch{ResponseWriter: httptest.NewRecorder()}
		logged := &readEndedRecorder{ResponseWriter: watch}
		noted := &productErrorRecorder{ResponseWriter: logged}
		answerScope(openLedger(http.MethodPost, "/api/v1/batches", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ended {
				noteServerEndedRead(w)
			}
			cancel()
			writeProductError(w, http.StatusBadRequest, ErrorBatchFileInvalid, "line 1 is not JSON", nil)
		}))).ServeHTTP(noted, httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx))
		if ended && (!watch.answered || noted.code != ErrorBatchFileInvalid) {
			t.Errorf("the server ended the read: answered=%v noted %q, want the refusal %s", watch.answered, noted.code, ErrorBatchFileInvalid)
		}
		if logged.ended != ended {
			t.Errorf("the server ended the read: %v, the access log noted %v", ended, logged.ended)
		}
		if !ended && (watch.answered || noted.code != "") {
			t.Errorf("a client that left was answered (noted %q)", noted.code)
		}
	}
}

// readEndedRecorder notes the server ending a body's read, as the access
// log does from outside the request's scope.
type readEndedRecorder struct {
	http.ResponseWriter
	ended bool
}

func (w *readEndedRecorder) NoteServerEndedRead()        { w.ended = true }
func (w *readEndedRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// productErrorRecorder notes the product error a response carries, as the
// access log does.
type productErrorRecorder struct {
	http.ResponseWriter
	code   string
	params map[string]any
}

func (w *productErrorRecorder) NoteProductError(code string, params map[string]any) {
	w.code, w.params = code, params
}
func (w *productErrorRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// The proxy forwards a plugin route's call without marking it: the plugin
// host marks a call that is not a read right before it sends it, once the
// plugin runs and has a slot, so its refusals before that stand (ADR 0147
// decisions 2 and 3 B; pluginhost's TestACallThatIsNotAReadIsMarkedBeforeItIsSent).
func TestAPluginCallIsForwardedUnmarkedForThePluginHostToMark(t *testing.T) {
	var marksAtForward []int64
	rig := newDynamicRig(t, []DynamicRoute{dynRoute("GET", "/items", DynamicMember), dynRoute("POST", "/items", DynamicMember)}, func(d *Deps) {
		forward := d.Extensions.Dynamic.Forward
		d.Extensions.Dynamic.Forward = func(ctx context.Context, route *DynamicRoute, req *http.Request, c DynamicCaller) (*http.Response, error) {
			marksAtForward = append(marksAtForward, rpccontext.LedgerFrom(ctx).Marks(rpccontext.CallSend))
			if rpccontext.LedgerFrom(ctx) == nil {
				t.Errorf("%s forwarded without the request's ledger", route.Method)
			}
			return forward(ctx, route, req, c)
		}
	})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if rec := rig.do(rig.write, method, "/api/v1/x/acme_fake/items", ""); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", method, rec.Code, rec.Body)
		}
	}
	if len(marksAtForward) != 2 || marksAtForward[0] != 0 || marksAtForward[1] != 0 {
		t.Fatalf("calls marked as each was forwarded = %v, want [0 0]", marksAtForward)
	}
}

// A plugin route's ledger opens where the request is forwarded, as a
// compiled route's opens where its handler begins: a refusal its own checks
// write before the request leaves (here the feature's availability, read
// from storage that refused) stands as the refusal, and the plugin is not
// called (ADR 0147 decision 3 B).
func TestAPluginRouteRefusedBeforeItIsForwardedAnswersTheRefusal(t *testing.T) {
	rig := newDynamicRig(t, []DynamicRoute{dynRoute("POST", "/items", DynamicMember, func(r *DynamicRoute) { r.Feature = "acme.backup" })})
	rig.src.set(map[featuregate.Key]featuregate.Availability{"acme.backup": {Access: featuregate.Locked,
		Notice: messages.WrapProductError(messages.ErrorFeatureUnavailable, "the feature's availability could not be read", nil, ledgerRefusal())}})
	rec := rig.do(rig.write, http.MethodPost, "/api/v1/x/acme_fake/items", "")
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != refusalAnswer || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("refused before forwarding: %d %v %s, want 503 %s", rec.Code, rec.Header(), rec.Body, refusalAnswer)
	}
	if n := rig.dyn.calls.Load(); n != 0 {
		t.Fatalf("plugin called %d times, want none", n)
	}
}

// A cluster answer's cause (a member's database address, the driver's
// words) is logged with the answer, never sent: the body has the code and
// its fixed text, as a refusal and as the unknown outcome it becomes
// (ADR 0147 decision 3 A).
func TestAClusterAnswersCauseIsLoggedNotSent(t *testing.T) {
	cause := errors.New("dial tcp 192.0.2.7:9001: connect: connection refused")
	refusal := messages.Retryable(messages.ErrorClusterLeaderChanging, time.Second, nil, "the cluster database is changing its leader").Wrapping(cause)
	for _, tc := range []struct {
		name   string
		route  [2]string
		status int
	}{
		{"a refusal that stands", [2]string{http.MethodGet, "/api/v1/settings"}, http.StatusServiceUnavailable},
		{"an unknown outcome", [2]string{http.MethodPost, "/api/v1/nodes/{uuid}/doctor"}, http.StatusInternalServerError},
	} {
		rec := httptest.NewRecorder()
		noted := &productErrorRecorder{ResponseWriter: rec}
		answerScope(openLedger(tc.route[0], tc.route[1], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeErr(w, http.StatusConflict, fmt.Errorf("list: %w", refusal))
		}))).ServeHTTP(noted, httptest.NewRequest(tc.route[0], "/", nil))
		if rec.Code != tc.status {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
		if body := rec.Body.String(); strings.Contains(body, "192.0.2.7") || strings.Contains(body, "connection refused") {
			t.Errorf("%s: the body carries the cause: %s", tc.name, body)
		}
		if noted.params["cause"] != cause.Error() {
			t.Errorf("%s: the access log noted %v, want the cause", tc.name, noted.params)
		}
	}
}

// beginLedger marks a request's drain Outcome unknown immediately for routes
// that are neither read routes nor ledger-complete (they may commit without
// r.Context() or change local disk), while leaving read routes and
// ledger-complete routes clean until a send is marked (ADR 0147 decision 2).
func TestOpenLedgerMarksDrainOutcomeOnlyWhenWritesMayBeUnrecorded(t *testing.T) {
	run := func(method, pattern string, work func(*http.Request)) bool {
		ctx, outcome := rpccontext.WithOutcome(context.Background())
		req := httptest.NewRequest(method, "/", nil).WithContext(ctx)
		answerScope(openLedger(method, pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if work != nil {
				work(r)
			}
		}))).ServeHTTP(httptest.NewRecorder(), req)
		return outcome.Unknown()
	}

	// Read route: clean without sends, unknown if a send is marked.
	if run(http.MethodGet, "/api/v1/settings", nil) {
		t.Fatal("read route with no sends marked outcome unknown")
	}
	if !run(http.MethodGet, "/api/v1/settings", func(r *http.Request) { rpccontext.Mark(r.Context(), rpccontext.CommitSend) }) {
		t.Fatal("read route after CommitSend did not mark outcome unknown")
	}

	// Ledger-complete write route: clean before sends, unknown once any send is marked.
	if run(http.MethodDelete, "/api/v1/deployments/{id}", nil) {
		t.Fatal("ledger-complete route before any send marked outcome unknown")
	}
	for _, kind := range []rpccontext.Send{rpccontext.CommitSend, rpccontext.RPCSend, rpccontext.CallSend} {
		if !run(http.MethodDelete, "/api/v1/deployments/{id}", func(r *http.Request) { rpccontext.Mark(r.Context(), kind) }) {
			t.Fatalf("ledger-complete route after %s did not mark outcome unknown", kind)
		}
	}

	// Unclassified write routes (including mutating GETs): unknown as soon as
	// the handler begins, even if no send reached r.Context().
	for _, route := range [][2]string{
		{http.MethodPost, "/api/v1/deployments"},
		{http.MethodGet, "/api/v1/kube/clusters/{uuid}/manifest"},
		{http.MethodPost, "/api/v1/x/{plugin}/*"},
	} {
		if !run(route[0], route[1], nil) {
			t.Fatalf("unclassified route %s %s did not mark outcome unknown", route[0], route[1])
		}
	}
}
