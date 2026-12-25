package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// scriptedExtension is a compiled extension whose routes a test answers.
type scriptedExtension struct {
	routes []RouteSpec
	answer *http.HandlerFunc
}

func (scriptedExtension) Name() string { return "fake" }
func (e scriptedExtension) Routes(m Mounter) {
	for _, spec := range e.routes {
		m.Handle(spec, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*e.answer)(w, r) }))
	}
}

// extensionAudit is a router with a compiled extension "fake" and a plugin
// package "acme_fake", whose events are in memory.
type extensionAudit struct {
	*tokenRig
	memory   *auditlogtest.Memory
	features *switchSource
	member   string
	// compiled and plugin answer the routes of the two.
	compiled http.HandlerFunc
	dyn      *fakeDynamic
}

func newExtensionAudit(t *testing.T, routes []RouteSpec, packaged ...DynamicRoute) *extensionAudit {
	t.Helper()
	st, memory := auditedStore(t)
	x := &extensionAudit{memory: memory, features: &switchSource{}, dyn: newFakeDynamic(t, packaged...)}
	x.compiled = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	x.allow(featuregate.Full)
	gate := mustGate(t, x.features, featuregate.Feature{Key: "fake.things"})
	x.tokenRig = newTokenRigOn(t, st, func(d *Deps) {
		d.Extensions = ExtensionDeps{Features: gate, Dynamic: x.dyn.ext(), Extensions: []Extension{scriptedExtension{routes, &x.compiled}}}
	})
	var err error
	if x.member, err = managementSessionTestToken(t, st, x.signer, auth.Claims{Username: "ann", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *extensionAudit) allow(access featuregate.Access) {
	x.features.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: access}})
}

// by is the event of a request made with the session bearer.
func (x *extensionAudit) by(bearer, action, result, code string) auditlog.Event {
	x.t.Helper()
	claims, err := x.signer.Verify(bearer)
	if err != nil {
		x.t.Fatal(err)
	}
	return auditlog.Event{TenantID: 1, ActorKind: auditlog.ActorSession, ActorUserID: claims.UserID, ActorName: claims.Username,
		Action: action, Result: result, Code: code, ClientAddr: "192.0.2.1", CredentialRef: auth.SessionRef(claims.SessionID)}
}

func statusOnly(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

const compiledRoot, pluginRoot = "/api/v1/x/fake", "/api/v1/x/acme_fake"

// Every end of a write request to a compiled extension's route: what is
// refused or fails is recorded like on a core route, and a success the
// extension said nothing about leaves one event of the core's.
func TestCompiledExtensionRoutesAreRecorded(t *testing.T) {
	x := newExtensionAudit(t, []RouteSpec{
		{Method: "POST", Pattern: "/x/fake/things", Access: AccessAdmin, Action: "fake.create", Feature: "fake.things"},
		{Method: "PUT", Pattern: "/x/fake/things/{id}", Community: true},
		{Method: "PATCH", Pattern: "/x/fake/things/{id}", Action: "users.manage", Community: true},
		{Method: "DELETE", Pattern: "/x/fake/things", Access: AccessAdminSession, Action: "fake.clear", Community: true},
		{Method: "POST", Pattern: "/x/fake/compute", Action: "fake.compute", Community: true, AuditExempt: ReadOnlyComputePost},
		{Method: "GET", Pattern: "/x/fake/things", Action: "fake.list", Community: true},
	})
	claims, err := x.signer.Verify(x.session)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := x.st.InTenant(store.DefaultTenantID).CreatePlatformToken(claims.UserID, "ci", store.PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	aborts := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if status != 0 {
				w.WriteHeader(status)
			}
			panic(http.ErrAbortHandler)
		}
	}
	unchanged := func(w http.ResponseWriter, r *http.Request) {
		MarkAuditUnchanged(r.Context())
		w.WriteHeader(http.StatusOK)
	}
	records := func(result, code string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			a := (&apiHandlers{}).audit(r)
			a.Action = "fake.own"
			_ = x.st.AppendAudit(r.Context(), a, store.AuditObject{}, result, code)
			MarkAuditUnchanged(r.Context()) // does not hide the event
			w.WriteHeader(status)
		}
	}
	var direct, waiting []auditlog.Event
	for _, c := range []struct {
		name, bearer, method, path string
		access                     featuregate.Access
		h                          http.HandlerFunc
		action, result, code       string // none for a request that leaves nothing
	}{
		{"a silent success", x.session, "POST", "/things", featuregate.Full, statusOnly(201), "fake.create", "ok", ""},
		{"a success without a word", x.session, "POST", "/things", featuregate.Full, func(http.ResponseWriter, *http.Request) {}, "fake.create", "ok", ""},
		{"a route without an action", x.member, "PUT", "/things/7", featuregate.Full, statusOnly(204), "fake.put", "ok", ""},
		{"an action that is the core's", x.session, "PATCH", "/things/7", featuregate.Full, statusOnly(204), "fake.patch", "ok", ""},
		{"cut off after its status", x.session, "DELETE", "/things", featuregate.Full, aborts(200), "fake.clear", "ok", ""},
		{"its own event", x.session, "POST", "/things", featuregate.Full, records("ok", "", 200), "fake.own", "ok", ""},
		{"its own refusal", x.session, "POST", "/things", featuregate.Full, records("refused", "FAKE_NO", 409), "fake.own", "refused", "FAKE_NO"},
		{"its own refusal, answered 200", x.session, "POST", "/things", featuregate.Full, records("failed", "FAKE_HALF", 200), "fake.own", "failed", "FAKE_HALF"},
		{"nothing changed", x.session, "POST", "/things", featuregate.Full, unchanged, "", "", ""},
		{"exempt", x.member, "POST", "/compute", featuregate.Full, statusOnly(200), "", "", ""},
		{"a redirect", x.session, "POST", "/things", featuregate.Full, statusOnly(303), "", "", ""},
		{"cut off before its status", x.session, "DELETE", "/things", featuregate.Full, aborts(0), "", "", ""},
		{"a read", x.session, "GET", "/things", featuregate.Full, statusOnly(200), "", "", ""},
		{"a read that fails", x.session, "GET", "/things", featuregate.Full, statusOnly(500), "", "", ""},
		{"nobody", "", "POST", "/things", featuregate.Full, statusOnly(200), "", "", ""},

		{"the feature is locked", x.session, "POST", "/things", featuregate.Locked, statusOnly(200), "fake.create", "refused", "FEATURE_UNAVAILABLE"},
		{"the feature is hidden", x.session, "POST", "/things", featuregate.Hidden, statusOnly(200), "fake.create", "refused", "*"},
		{"the action", x.member, "POST", "/things", featuregate.Full, statusOnly(200), "fake.create", "refused", ErrorAdministratorRequired},
		{"exempt and refused", x.member, "POST", "/compute", featuregate.Full, answers(422, messages.NewProductError("FAKE_BAD", "bad", nil)), "fake.compute", "refused", "FAKE_BAD"},
		{"a failure", x.session, "POST", "/things", featuregate.Full, answers(500, errors.New(auditSentinel)), "fake.create", "failed", messages.ErrorInternal},
		{"nothing changed, then a failure", x.session, "POST", "/things", featuregate.Full, func(w http.ResponseWriter, r *http.Request) {
			MarkAuditUnchanged(r.Context())
			w.WriteHeader(502)
		}, "fake.create", "failed", messages.GenericErrorCode(502)},
		{"an unknown outcome", x.session, "POST", "/things", featuregate.Full, answers(500, errUnknownOutcome), "fake.create", "failed", messages.ErrorClusterWriteOutcomeUnknown},
	} {
		x.allow(c.access)
		x.compiled = c.h
		before := len(x.memory.Events())
		rec := httptest.NewRecorder()
		func() {
			defer func() {
				if p := recover(); p != nil && p != http.ErrAbortHandler {
					panic(p)
				}
			}()
			x.h.ServeHTTP(rec, httptestRequest(c.method, compiledRoot+c.path, c.bearer))
		}()
		at := c.result == "ok" || c.action == "fake.own" || c.code == messages.ErrorClusterWriteOutcomeUnknown
		if got := len(x.memory.Events()) - before; at != (got == 1) || got > 1 {
			t.Errorf("%s: %d events within the request, answered %d %s", c.name, got, rec.Code, rec.Body)
		}
		if c.result == "" {
			continue
		}
		if c.code == "*" {
			c.code = answerCode(t, rec)
		}
		e := x.by(c.bearer, c.action, c.result, c.code)
		if at {
			direct = append(direct, e)
		} else {
			waiting = append(waiting, e)
		}
	}
	// A platform token is named as such.
	x.allow(featuregate.Full)
	if rec := x.do(token, "PUT", compiledRoot+"/things/7", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("a read token = %d %s", rec.Code, rec.Body)
	}
	e := x.by(x.session, "fake.put", auditlog.ResultRefused, ErrorPlatformTokenReadOnly)
	e.ActorKind, e.CredentialRef = auditlog.ActorPlatformToken, token[:12]
	wantEvents(t, recorded(t, x.st, x.memory), append(direct, append(waiting, e)...))
}

// A plugin package's routes are recorded in the same way. What a plugin says
// about its own request, an unknown outcome included, is taken for a code and
// no more.
func TestPluginPackageRoutesAreRecorded(t *testing.T) {
	long := strings.Repeat("A", auditlog.MaxCode+1)
	x := newExtensionAudit(t, nil,
		dynRoute("POST", "/admin", DynamicAdmin),
		dynRoute("POST", "/items", DynamicMember, func(r *DynamicRoute) {
			r.Action = "acme_fake.add"
			r.Codes = []string{"ACME_BUSY", "acme busy", long, messages.ErrorClusterWriteOutcomeUnknown}
		}),
		dynRoute("GET", "/items", DynamicMember))
	says := func(status int, code string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(PluginProductErrorHeader, "1")
			writeJSON(w, status, map[string]any{"code": code, "message": auditSentinel, "reason": "x"})
		}
	}
	var direct, waiting []auditlog.Event
	for _, c := range []struct {
		name, bearer, method, path string
		h                          http.HandlerFunc
		status                     int
		action, result, code       string
	}{
		{"a success", x.member, "POST", "/items", statusOnly(201), 201, "acme_fake.add", "ok", ""},
		{"a read", x.member, "GET", "/items", statusOnly(200), 200, "", "", ""},
		{"nobody", "", "POST", "/items", statusOnly(200), 401, "", "", ""},
		{"the action", x.member, "POST", "/admin", statusOnly(200), 403, "acme_fake.x", "refused", ErrorAdministratorRequired},
		{"a code of its own", x.member, "POST", "/items", says(409, "ACME_BUSY"), 409, "acme_fake.add", "refused", "ACME_BUSY"},
		{"a code that is none", x.member, "POST", "/items", says(409, "acme busy"), 409, "acme_fake.add", "refused", messages.GenericErrorCode(409)},
		{"a code without end", x.member, "POST", "/items", says(500, long), 500, "acme_fake.add", "failed", messages.ErrorInternal},
		{"no code", x.member, "POST", "/items", statusOnly(503), 503, "acme_fake.add", "failed", messages.GenericErrorCode(503)},
		{"its own unknown outcome", x.member, "POST", "/items", says(500, messages.ErrorClusterWriteOutcomeUnknown), 500, "acme_fake.add", "failed", messages.ErrorClusterWriteOutcomeUnknown},
	} {
		x.dyn.serve(c.h)
		before := len(x.memory.Events())
		if rec := x.do(c.bearer, c.method, pluginRoot+c.path, ""); rec.Code != c.status {
			t.Fatalf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
		if got := len(x.memory.Events()) - before; (got == 1) != (c.result == "ok") || got > 1 {
			t.Errorf("%s: %d events within the request", c.name, got)
		}
		if c.result == "" {
			continue
		}
		if e := x.by(c.bearer, c.action, c.result, c.code); c.result == "ok" {
			direct = append(direct, e)
		} else {
			waiting = append(waiting, e)
		}
	}
	got := recorded(t, x.st, x.memory)
	wantEvents(t, got, append(direct, waiting...))
	if strings.Contains(fmt.Sprintf("%+v", got), auditSentinel) {
		t.Errorf("an event holds the text of an error: %+v", got)
	}
}

// Every success of a signed-in caller is on record, however many there are.
// What a plugin calls an unknown outcome stays within the limits.
func TestAFallbackOkOfASignedInCallerIsNeverRateLimited(t *testing.T) {
	x := newExtensionAudit(t, []RouteSpec{{Method: "POST", Pattern: "/x/fake/things", Community: true}},
		dynRoute("POST", "/items", DynamicMember, func(r *DynamicRoute) { r.Codes = []string{messages.ErrorClusterWriteOutcomeUnknown} }))
	const n = 300
	for range n {
		x.do(x.member, "POST", compiledRoot+"/things", "")
		x.do(x.member, "POST", pluginRoot+"/items", "")
	}
	if got := len(x.memory.Events()); got != 2*n {
		t.Errorf("%d events of %d successes", got, 2*n)
	}
	x.dyn.serve(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(PluginProductErrorHeader, "1")
		writeJSON(w, 500, map[string]any{"code": messages.ErrorClusterWriteOutcomeUnknown, "reason": "x"})
	})
	for range 50 {
		x.do(x.member, "POST", pluginRoot+"/items", "")
	}
	if c, _ := x.st.AuditCounters(); len(x.memory.Events()) != 2*n || c.Dropped[store.AuditDropRateLimited] < 25 {
		t.Errorf("%d events at once and %v dropped, want the plugin's unknown outcomes limited", len(x.memory.Events())-2*n, c.Dropped)
	}
}

func publicSpecs() ([]RouteSpec, DynamicRoute) {
	return []RouteSpec{
			{Method: "POST", Pattern: "/x/fake/hook", Access: AccessPublic, Action: "fake.hook", Community: true},
			{Method: "PUT", Pattern: "/x/fake/hook", Access: AccessPublic, Community: true},
			{Method: "PATCH", Pattern: "/x/fake/hook", Access: AccessPublic, Community: true, AuditExempt: AuditedSessionChunk},
			{Method: "GET", Pattern: "/x/fake/hook", Access: AccessPublic, Community: true},
		}, dynRoute("POST", "/hook", DynamicPublic, func(r *DynamicRoute) {
			r.Action, r.RatePerMinute, r.RateBurst = "acme_fake.hook", 100_000, 100_000
		})
}

// A success of a route anyone may call names the extension, the default tenant
// and the client. Its refusals leave nothing.
func TestAPublicRouteNamesTheExtension(t *testing.T) {
	compiled, packaged := publicSpecs()
	x := newExtensionAudit(t, compiled, packaged)
	call := func(method, path string, h http.HandlerFunc) {
		t.Helper()
		x.compiled = h
		x.dyn.serve(h)
		req := httptestRequest(method, path, x.session) // a credential changes nothing
		req.RemoteAddr = "198.51.100.7:4000"
		if rec := serve(x.h, req); rec.Code == http.StatusNotFound {
			t.Fatalf("%s %s = %d %s", method, path, rec.Code, rec.Body)
		}
	}
	call("POST", compiledRoot+"/hook", statusOnly(200))
	call("PUT", compiledRoot+"/hook", statusOnly(204))
	call("POST", pluginRoot+"/hook", statusOnly(202))
	for _, h := range []http.HandlerFunc{statusOnly(400), statusOnly(403), statusOnly(500), statusOnly(303), answers(500, errUnknownOutcome),
		func(_ http.ResponseWriter, r *http.Request) { MarkAuditUnchanged(r.Context()) }} {
		call("POST", compiledRoot+"/hook", h)
	}
	call("POST", pluginRoot+"/hook", statusOnly(400))
	call("PATCH", compiledRoot+"/hook", statusOnly(200))
	call("GET", compiledRoot+"/hook", statusOnly(200))
	event := func(name, action string) auditlog.Event {
		return auditlog.Event{TenantID: 1, ActorKind: auditlog.ActorExtension, ActorName: name, Action: action, Result: auditlog.ResultOK, ClientAddr: "198.51.100.7"}
	}
	for _, e := range x.memory.Events() {
		if e.RequestID == "" {
			t.Errorf("%s has no request id", e.Action)
		}
	}
	wantEvents(t, recorded(t, x.st, x.memory), []auditlog.Event{event("fake", "fake.hook"), event("fake", "fake.put"), event("acme_fake", "acme_fake.hook")})
}

// However many addresses call public routes, and whatever rate a package gives
// its own, the rows stay within one budget, and the room of failed sign-ins is
// untouched.
func TestAFloodOfAPublicRouteStaysWithinItsBudget(t *testing.T) {
	compiled, packaged := publicSpecs()
	x := newExtensionAudit(t, compiled, packaged)
	const groups, burst = 1000, 60
	served := 0
	for i := range groups {
		for _, path := range []string{compiledRoot + "/hook", pluginRoot + "/hook"} {
			req := httptestRequest("POST", path, "")
			req.RemoteAddr = fmt.Sprintf("[2001:db8:%x:%x::%x]:4000", i/256, i%256, i+1)
			if rec := serve(x.h, req); rec.Code/100 == 2 {
				served++
			}
		}
	}
	rows := len(x.memory.Events())
	// The budget refills by one every two seconds while the test runs.
	if served != 2*groups || rows < burst || rows > burst+60 {
		t.Errorf("%d rows of %d calls, want about %d", rows, served, burst)
	}
	if c, _ := x.st.AuditCounters(); c.Dropped[store.AuditDropRateLimited] != uint64(served-rows) {
		t.Errorf("%v dropped, want the other %d counted", c.Dropped, served-rows)
	}
	failed := store.SystemAudit(store.AuditSourceAutomation, "auth.login")
	x.st.RecordRefusal(failed, store.AuditObject{}, store.AuditResultRefused, "INVALID_CREDENTIALS", store.RefusalFromAddr(1, "198.51.100.7"))
	_ = x.st.Close()
	if got := x.memory.Events(); len(got) != rows+1 || got[rows].Code != "INVALID_CREDENTIALS" {
		t.Errorf("the failed sign-in was not recorded beside the flood")
	}
}

// One network counts as one client, however many addresses it uses.
func TestAPublicRouteCountsANetworkOnce(t *testing.T) {
	compiled, packaged := publicSpecs()
	x := newExtensionAudit(t, compiled, packaged)
	for i := range 40 {
		req := httptestRequest("POST", pluginRoot+"/hook", "")
		req.RemoteAddr = fmt.Sprintf("[2001:db8::%x]:4000", i+1)
		serve(x.h, req)
	}
	if got := x.memory.Events(); len(got) < 20 || len(got) > 25 || got[1].ClientAddr != "2001:db8::2" {
		t.Errorf("%d events of one network, want about 20 with their full addresses", len(got))
	}
}

func TestAuditExemptIsCheckedWhenMounted(t *testing.T) {
	for name, c := range map[string]struct {
		spec RouteSpec
		want string
	}{
		"a GET route": {RouteSpec{Method: "GET", Pattern: "/x/fake/a", Community: true, AuditExempt: ReadOnlyComputePost},
			"api: extension fake: GET /api/v1/x/fake/a: a GET route leaves no audit event and cannot be exempt"},
		"an unknown value": {RouteSpec{Method: "POST", Pattern: "/x/fake/a", Community: true, AuditExempt: AuditedSessionChunk + 1},
			"api: extension fake: POST /api/v1/x/fake/a: unknown audit exemption 3"},
	} {
		if got := routerPanic(Deps{Extensions: ExtensionDeps{Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{c.spec}}}}}); got != c.want {
			t.Errorf("%s: panic = %q, want %q", name, got, c.want)
		}
	}
	h := Router(Deps{Extensions: ExtensionDeps{Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
		{Method: "POST", Pattern: "/x/fake/a", Community: true, AuditExempt: ReadOnlyComputePost},
		{Method: "PUT", Pattern: "/x/fake/a", Access: AccessPublic, SignIn: true, Community: true, AuditExempt: AuditedSessionChunk},
	}}}}})
	lines, err := RouteInventory(h)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range lines {
		if strings.Contains(line, "/x/fake/") {
			got = append(got, line)
		}
	}
	if want := []string{
		"POST /api/v1/x/fake/a [access=read] [community] [audit-exempt=read-only-compute-post]",
		"PUT /api/v1/x/fake/a [access=public] [community] [audit-exempt=audited-session-chunk] [sign-in]",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("inventory = %q, want %q", got, want)
	}
}

// Without audit events no extension route has a mark or another writer around
// the answer, and MarkAuditUnchanged does nothing.
func TestWithoutAuditExtensionRoutesAreServedAsBefore(t *testing.T) {
	seen := 0
	answer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen++
		if r.Context().Value(auditMarkKey{}) != nil || r.Context().Value(auditedExtensionKey{}) != nil {
			t.Errorf("%s %s has a mark", r.Method, r.URL.Path)
		}
		for outer := w; outer != nil; {
			if _, ok := outer.(*statusWriter); ok {
				t.Errorf("%s %s is watched", r.Method, r.URL.Path)
			}
			u, ok := outer.(interface{ Unwrap() http.ResponseWriter })
			if !ok {
				break
			}
			outer = u.Unwrap()
		}
		MarkAuditUnchanged(r.Context())
		MarkAuditUnchanged(context.Background())
		_, _ = io.WriteString(w, "ok")
	})
	rig := newTokenRig(t, func(d *Deps) {
		d.Extensions.Extensions = []Extension{scriptedExtension{[]RouteSpec{
			{Method: "POST", Pattern: "/x/fake/things", Community: true},
			{Method: "POST", Pattern: "/x/fake/hook", Access: AccessPublic, Community: true},
		}, &answer}}
	})
	for _, path := range []string{"/things", "/hook"} {
		if rec := rig.do(rig.session, "POST", compiledRoot+path, ""); rec.Code != 200 || rec.Body.String() != "ok" {
			t.Errorf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	if seen != 2 {
		t.Errorf("%d requests served, want 2", seen)
	}
}
