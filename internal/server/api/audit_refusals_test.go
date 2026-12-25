package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// recorded ends st, which stores the refusals that still wait, and is every
// event without its time and request id.
func recorded(t *testing.T, st *store.Store, memory *auditlogtest.Memory) []auditlog.Event {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.AuditCounters(); c.Unreported != 0 || !reflect.DeepEqual(c.Dropped, map[string]uint64{
		store.AuditDropFailed: 0, store.AuditDropTimeout: 0, store.AuditDropInvalid: 0,
		store.AuditDropRateLimited: 0, store.AuditDropBufferFull: 0, store.AuditDropShutdown: 0}) {
		t.Errorf("counters = %+v, want nothing lost", c)
	}
	events := memory.Events()
	for i := range events {
		if events[i].At == 0 {
			t.Errorf("event %d has no time", i)
		}
		events[i].At, events[i].RequestID = 0, ""
	}
	return events
}

func wantEvents(t *testing.T, got, want []auditlog.Event) {
	t.Helper()
	for i := range max(len(got), len(want)) {
		switch {
		case i >= len(got):
			t.Errorf("missing %+v", want[i])
		case i >= len(want):
			t.Errorf("unexpected %+v", got[i])
		case got[i] != want[i]:
			t.Errorf("event %d = %+v\nwant %+v", i, got[i], want[i])
		}
	}
}

func answerCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v", rec.Body, err)
	}
	return body.Code
}

// A write that is refused leaves one event with the code it was answered,
// whichever check behind the authentication refused it, and the object its
// path names.
func TestRefusedWritesAreRecorded(t *testing.T) {
	st, memory := auditedStore(t)
	rig := newTokenRigOn(t, st)
	claims, err := rig.signer.Verify(rig.session)
	if err != nil {
		t.Fatal(err)
	}
	memberSession, err := managementSessionTestToken(t, st, rig.signer, auth.Claims{Username: "ann", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	member, err := rig.signer.Verify(memberSession)
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{}
	for _, scope := range []string{store.PlatformTokenWrite, store.PlatformTokenRead} {
		value, _, err := st.InTenant(store.DefaultTenantID).CreatePlatformToken(claims.UserID, scope, scope, nil)
		if err != nil {
			t.Fatal(err)
		}
		tokens[scope] = value
	}
	byAdmin := auditlog.Event{TenantID: 1, ActorKind: store.AuditActorSession, ActorUserID: claims.UserID, ActorName: "admin",
		Result: auditlog.ResultRefused, ClientAddr: "192.0.2.1", CredentialRef: auth.SessionRef(claims.SessionID)}
	byMember := byAdmin
	byMember.ActorUserID, byMember.ActorName, byMember.CredentialRef = member.UserID, "ann", auth.SessionRef(member.SessionID)
	byToken := func(scope string) auditlog.Event {
		e := byAdmin
		e.ActorKind, e.CredentialRef = store.AuditActorPlatformToken, tokens[scope][:12]
		return e
	}
	const classes, node = "/api/v1/priority-classes", "0123456789abcdef0123456789abcdef"
	var want []auditlog.Event
	for _, c := range []struct {
		name, bearer, method, path, body string
		status                           int
		by                               auditlog.Event
		action, kind, id, code           string
	}{
		{"a login session is needed", tokens[store.PlatformTokenWrite], "POST", "/api/v1/users", `{"username":"` + auditSentinel + `"}`,
			403, byToken(store.PlatformTokenWrite), "users.manage", "", "", ErrorPlatformTokenNotAllowed},
		{"the terminal needs one too", tokens[store.PlatformTokenWrite], "GET", "/api/v1/nodes/" + node + "/terminal", "",
			403, byToken(store.PlatformTokenWrite), auditRouteAction("GET", "/api/v1/nodes/{uuid}/terminal"), "node", node, ErrorPlatformTokenNotAllowed},
		{"the token only reads", tokens[store.PlatformTokenRead], "PUT", classes + "/high", `{}`,
			403, byToken(store.PlatformTokenRead), "priority_classes.manage", "priority_class", "high", ErrorPlatformTokenReadOnly},
		{"the action", memberSession, "DELETE", classes + "/high", "",
			403, byMember, "priority_classes.manage", "priority_class", "high", ErrorAdministratorRequired},
		{"a body nobody can read", rig.session, "POST", classes, `{"name":"` + auditSentinel, 400, byAdmin, "priority_classes.manage", "", "", ""},
		{"nothing there", rig.session, "DELETE", classes + "/none", "", 404, byAdmin, "priority_classes.manage", "priority_class", "none", ""},
		{"it is there already", rig.session, "POST", classes, `{"name":"high","value":3}`, 409, byAdmin, "priority_classes.manage", "", "", ""},
		{"a route that was removed", rig.session, "PUT", "/api/v1/nodes/" + node + "/network", `{}`, 410, byAdmin, "networks.manage", "node", node, ""},
		{"a route without an action", rig.session, "POST", "/api/v1/auth/password", `{"current_password":"` + auditSentinel + `","new_password":"` + auditSentinel + `-2"}`,
			0, byAdmin, auth.AuditPassword, "", "", ""},
	} {
		rec := rig.do(c.bearer, c.method, c.path+"?q="+auditSentinel, c.body)
		code := answerCode(t, rec)
		if rec.Code != c.status && (c.status != 0 || rec.Code < 400 || rec.Code > 499 || rec.Code == 401) || c.code != "" && code != c.code {
			t.Fatalf("%s: %d %s, want %d %s", c.name, rec.Code, rec.Body, c.status, c.code)
		}
		e := c.by
		e.Action, e.ObjectKind, e.ObjectID, e.Code = c.action, c.kind, c.id, code
		want = append(want, e)
	}
	got := recorded(t, st, memory)
	wantEvents(t, got, want)
	if text := fmt.Sprintf("%+v", got); strings.Contains(text, auditSentinel) || strings.Contains(text, tokens[store.PlatformTokenRead]) {
		t.Errorf("an event holds something of the request: %s", text)
	}
}

// outcomeRig serves handlers as routes behind managementAuth are, for a caller
// it is given.
type outcomeRig struct {
	st     *store.Store
	memory *auditlogtest.Memory
	claims auth.Claims
	event  auditlog.Event // what they all have in common
}

func newOutcomeRig(t *testing.T) *outcomeRig {
	st, memory := auditedStore(t)
	return &outcomeRig{st: st, memory: memory, claims: auth.Claims{UserID: 7, Username: "ann", TenantID: 3},
		event: auditlog.Event{TenantID: 3, ActorKind: store.AuditActorSession, ActorUserID: 7, ActorName: "ann", Action: "priority_classes.manage", ClientAddr: "192.0.2.1"}}
}

// request is one of classRoute.
func (o *outcomeRig) request(method string) *http.Request {
	return httptest.NewRequest(method, "/api/v1/priority-classes", nil)
}

func (o *outcomeRig) serve(w http.ResponseWriter, req *http.Request, pattern string, h http.HandlerFunc) {
	a := &apiHandlers{d: Deps{Store: o.st}}
	inner := auditOutcome(o.st, a.audit, auditMark(o.st, req.Method, pattern, h))
	r := chi.NewRouter()
	r.Use(middleware.RequestID, answerScope)
	r.Method(req.Method, pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: o.claims})))
	}))
	r.ServeHTTP(w, req)
}

func (o *outcomeRig) post(h http.HandlerFunc) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	o.serve(rec, o.request(http.MethodPost), "/api/v1/priority-classes", h)
	return rec
}

func (o *outcomeRig) left(result, code string) auditlog.Event {
	e := o.event
	e.Result, e.Code = result, code
	return e
}

func answers(status int, err error) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeErr(w, status, err) }
}

var errUnknownOutcome = messages.WrapProductError(messages.ErrorClusterWriteOutcomeUnknown, "it may have been saved", nil, errors.New("lost"))

// A write that fails leaves one event, also when its handler has no code for
// it, answers with one that no event may hold, or panics.
func TestFailedWritesAreRecorded(t *testing.T) {
	o := newOutcomeRig(t)
	failed := func(code string) auditlog.Event { return o.left(auditlog.ResultFailed, code) }
	var want []auditlog.Event
	for name, c := range map[string]struct {
		h      http.HandlerFunc
		status int
		code   string
	}{
		"an error without a code": {answers(500, errors.New("boom "+auditSentinel)), 500, messages.ErrorInternal},
		"a status alone":          {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }, 502, messages.GenericErrorCode(502)},
		"a code of its own":       {answers(500, messages.NewProductError("DISK_GONE", auditSentinel, map[string]any{"disk": auditSentinel})), 500, "DISK_GONE"},
		"a code that is none":     {answers(500, messages.NewProductError("not a code", "x", nil)), 500, messages.ErrorInternal},
		"a code without end":      {answers(500, messages.NewProductError(strings.Repeat("A", auditlog.MaxCode+1), "x", nil)), 500, messages.ErrorInternal},
	} {
		if rec := o.post(c.h); rec.Code != c.status {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		want = append(want, failed(c.code))
	}
	func() {
		defer func() {
			if p := recover(); p != "boom" {
				t.Errorf("the panic went on as %v", p)
			}
		}()
		o.post(func(http.ResponseWriter, *http.Request) { panic("boom") })
	}()
	want = append(want, failed(messages.ErrorInternal))
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Errorf("the abort went on as %v", p)
			}
		}()
		o.post(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	}()
	if n := len(o.memory.Events()); n != 0 {
		t.Fatalf("%d events were stored within the requests", n)
	}
	// What may have taken effect does not wait.
	if rec := o.post(answers(503, errUnknownOutcome)); rec.Code != 500 || len(o.memory.Events()) != 1 {
		t.Fatalf("an unknown outcome = %d %s with %d events, want one at once", rec.Code, rec.Body, len(o.memory.Events()))
	}
	want = append([]auditlog.Event{failed(messages.ErrorClusterWriteOutcomeUnknown)}, want...)
	got := recorded(t, o.st, o.memory)
	wantEvents(t, got, want)
	if strings.Contains(fmt.Sprintf("%+v", got), auditSentinel) {
		t.Errorf("an event holds the text or a parameter of an error: %+v", got)
	}
}

// A caller whose refusals used up every token still leaves the event of a
// write that may have taken effect.
func TestAnUnknownOutcomeIsRecordedAfterABurstOfRefusals(t *testing.T) {
	o := newOutcomeRig(t)
	for range 300 {
		o.post(answers(409, errors.New("again")))
	}
	if c, _ := o.st.AuditCounters(); c.Dropped[store.AuditDropRateLimited] == 0 {
		t.Fatal("300 refusals at once were within the limits")
	}
	unknown := func() (n int) {
		for _, e := range o.memory.Events() {
			if e.Result == auditlog.ResultFailed && e.Code == messages.ErrorClusterWriteOutcomeUnknown {
				n++
			}
		}
		return n
	}
	o.post(answers(500, errUnknownOutcome))
	if unknown() != 1 {
		t.Errorf("%d events of the unknown outcome, want one", unknown())
	}
	_ = o.st.Close()
	if unknown() != 1 {
		t.Errorf("%d events of the unknown outcome after the refusals, want one", unknown())
	}
}

// Both writers note the code, and the access log outside them still gets it
// with its parameters.
func TestTheAccessLogStillGetsCodeAndParams(t *testing.T) {
	o := newOutcomeRig(t)
	log := &productErrorRecorder{ResponseWriter: httptest.NewRecorder()}
	o.serve(log, o.request(http.MethodPost), "/api/v1/priority-classes", answers(409, messages.NewProductError("TAKEN", "taken", map[string]any{"name": "gold"})))
	if log.code != "TAKEN" || !reflect.DeepEqual(log.params, map[string]any{"name": "gold"}) {
		t.Errorf("the log got %s %v", log.code, log.params)
	}
	wantEvents(t, recorded(t, o.st, o.memory), []auditlog.Event{o.left(auditlog.ResultRefused, "TAKEN")})
}

// What a request changed before it failed stays on record beside the failure.
func TestAnOkEventAndALaterFailureKeepBoth(t *testing.T) {
	o := newOutcomeRig(t)
	a := &apiHandlers{d: Deps{Store: o.st}}
	o.post(func(w http.ResponseWriter, r *http.Request) {
		if err := o.st.CreatePriorityClass(a.audit(r), &store.PriorityClass{Name: "gold", Value: 3}); err != nil {
			t.Error(err)
		}
		writeErr(w, 500, errors.New("the second step"))
	})
	_ = o.st.Close()
	got := o.memory.Events()
	if len(got) != 2 || got[0].Result != auditlog.ResultOK || got[0].ObjectID != "gold" ||
		got[1].Result != auditlog.ResultFailed || got[0].RequestID == "" || got[0].RequestID != got[1].RequestID {
		t.Errorf("events = %+v, want the change and the failure of one request", got)
	}
}

// A handler that records its refusal or failure itself, with more than the
// middleware knows, leaves the only event.
func TestARefusalIsRecordedOnce(t *testing.T) {
	o := newOutcomeRig(t)
	a := &apiHandlers{d: Deps{Store: o.st}}
	o.post(func(w http.ResponseWriter, r *http.Request) {
		by := a.audit(r)
		o.st.RecordRefusal(by, store.PriorityClassAuditObject("gold"), store.AuditResultRefused, "TAKEN", store.RefusalByActor(by))
		writeErr(w, 409, errors.New("taken"))
	})
	o.post(func(w http.ResponseWriter, r *http.Request) {
		o.st.AppendUnknownOutcome(r.Context(), a.audit(r), store.PriorityClassAuditObject("gold"), errUnknownOutcome)
		writeErr(w, 500, errUnknownOutcome)
	})
	var got []string
	for _, e := range recorded(t, o.st, o.memory) {
		got = append(got, e.Result+" "+e.Code+" "+e.ObjectName)
	}
	if want := []string{"failed " + messages.ErrorClusterWriteOutcomeUnknown + " gold", "refused TAKEN gold"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
}

// A success, a request nobody is known for, a read, an exempt route and a
// request whose client left leave nothing.
func TestNothingIsRecordedFor401ExemptRoutesAndClientsThatLeft(t *testing.T) {
	st, memory := auditedStore(t)
	rig := newTokenRigOn(t, st)
	read := rig.st.InTenant(store.DefaultTenantID)
	claims, err := rig.signer.Verify(rig.session)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := read.CreatePlatformToken(claims.UserID, "ci", store.PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, bearer, method, path string
		status                     int
	}{
		{"no credential", "", "DELETE", "/api/v1/priority-classes/high", 401},
		{"an unknown token", "gwp_unknown", "DELETE", "/api/v1/priority-classes/high", 401},
		{"a read that finds nothing", rig.session, "GET", "/api/v1/deployments/99", 404},
		{"a read that is refused", token, "GET", "/api/v1/users", 403},
		{"the MCP switch, on an exempt route", token, "POST", "/api/v1/mcp", 403},
		{"an exempt route", rig.session, "POST", "/api/v1/deployments/99/units/suggest", 0},
	} {
		if rec := rig.do(c.bearer, c.method, c.path, `{`); rec.Code != c.status && (c.status != 0 || rec.Code < 400) {
			t.Fatalf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.status)
		}
	}
	if got := recorded(t, st, memory); len(got) != 0 {
		t.Errorf("events = %+v", got)
	}

	o := newOutcomeRig(t)
	a := &apiHandlers{d: Deps{Store: o.st}}
	unchanged := func(r *http.Request) {
		if err := o.st.SetDefaultPriorityClass(a.audit(r), "normal"); err != nil {
			t.Error(err)
		}
	}
	for _, h := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) { unchanged(r); w.WriteHeader(204) },
		func(w http.ResponseWriter, r *http.Request) { unchanged(r); w.WriteHeader(303) },
		func(_ http.ResponseWriter, r *http.Request) { unchanged(r) },
		answers(401, errors.New("sign in again")),
	} {
		o.post(h)
	}
	gone, leave := context.WithCancel(t.Context())
	leave()
	o.serve(httptest.NewRecorder(), o.request(http.MethodPost).WithContext(gone), "/api/v1/priority-classes", answers(500, context.Canceled))
	o.serve(httptest.NewRecorder(), o.request(http.MethodGet), "/api/v1/priority-classes", answers(500, errors.New("a read")))
	o.serve(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/v1/unlisted", nil), "/api/v1/unlisted", answers(500, errors.New("a route without a name")))
	// A connection the handler took over is no longer an answer.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.serve(w, r, "/api/v1/priority-classes", func(w http.ResponseWriter, r *http.Request) {
			unchanged(r)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")
			_ = conn.Close()
		})
	}))
	defer server.Close()
	resp, err := server.Client().Post(server.URL+"/api/v1/priority-classes", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := recorded(t, o.st, o.memory); len(got) != 0 {
		t.Errorf("events = %+v", got)
	}
}

// A refusal is in the record of whoever asked, also when the path names
// another tenant's object.
func TestARefusalIsFiledInTheCallersTenant(t *testing.T) {
	o := newOutcomeRig(t)
	o.serve(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/v1/users/4/disable", nil), "/api/v1/users/{id}/disable", answers(404, errors.New("no such user")))
	o.serve(httptest.NewRecorder(), httptest.NewRequest("PUT", "/api/v1/settings/branding", nil), "/api/v1/settings/{key}", answers(403, errors.New("no")))
	user, setting := o.left(auditlog.ResultRefused, messages.GenericErrorCode(404)), o.left(auditlog.ResultRefused, messages.GenericErrorCode(403))
	user.Action, user.ObjectKind, user.ObjectID = "users.manage", "user", "4"
	setting.Action, setting.ObjectKind, setting.ObjectID = "settings.manage", "setting", "branding"
	wantEvents(t, recorded(t, o.st, o.memory), []auditlog.Event{user, setting})
}

// What stands in the path in place of an id is not kept, a whole key least of
// all.
func TestAPastedKeyIsNotStoredAsAnObject(t *testing.T) {
	st, memory := auditedStore(t)
	rig := newTokenRigOn(t, st)
	full, prefix := auth.NewAPIKey()
	for _, id := range []string{full, prefix, "7" + auditSentinel} {
		if rec := rig.do(rig.session, http.MethodPut, "/api/v1/apikeys/"+id+"/scope", `{`); rec.Code < 400 || rec.Code > 499 {
			t.Fatalf("%s: %d %s", id, rec.Code, rec.Body)
		}
	}
	got := recorded(t, st, memory)
	if len(got) != 3 || got[0].ObjectKind+got[0].ObjectID != "" || got[1].ObjectKind != "api_key" || got[1].ObjectID != prefix || got[2].ObjectID != "" {
		t.Errorf("events = %+v", got)
	}
	if text := fmt.Sprintf("%+v", got); strings.Contains(text, full) || strings.Contains(text, auditSentinel) {
		t.Errorf("an event holds what the path held: %s", text)
	}
}

// Without audit events managementAuth is the chain it was.
func TestWithoutAuditNothingWatchesTheOutcome(t *testing.T) {
	plain, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	var seen http.ResponseWriter
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = w
		if r.Context().Value(auditMarkKey{}) != nil {
			t.Error("the request has a mark")
		}
	})
	for _, st := range []*store.Store{nil, plain} {
		rec := httptest.NewRecorder()
		who := func(*http.Request) store.Audit { t.Error("asked who it is"); return store.SystemAudit("", "") }
		auditOutcome(st, who, h).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/priority-classes", nil))
		if seen != http.ResponseWriter(rec) {
			t.Errorf("a store without audit events wraps the writer in %T", seen)
		}
	}
}
