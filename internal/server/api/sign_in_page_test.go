package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestAConnectorSignIn' ./internal/server/api/

// signInPageRig is a router over a store with the tenant "second" and one
// sign-in entry, acme, and the finisher it hands the modules.
type signInPageRig struct {
	h      http.Handler
	finish SignInFinisher
	st     *store.Store
}

func newSignInPageRig(t *testing.T, red fakeRedeemer, configure func(*ExtensionDeps), policy ...auth.SessionPolicy) *signInPageRig {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "sign-in.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.CreateTenant(context.Background(), store.NewTenant{Slug: "second", Name: "Second"}, func() *store.TenantLimit { return nil }); err != nil {
		t.Fatal(err)
	}
	rig := &signInPageRig{st: st}
	ext := ExtensionDeps{Features: mustGate(t, nil, featuregate.Feature{Key: "fake.things"}), Accounts: red, Finish: &rig.finish,
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true, SignIn: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}
	if configure != nil {
		configure(&ext)
	}
	rig.h = Router(Deps{Store: st, Bus: st.Bus, Extensions: ext}, policy...)
	return rig
}

// get answers a GET of path with cookies.
func (rig *signInPageRig) get(path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptestRequest(http.MethodGet, path, "")
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	return serve(rig.h, req)
}

// options are the sign-in options of the page of the tenant slug, /login's
// for "".
func (rig *signInPageRig) options(t *testing.T, slug string, cookies ...*http.Cookie) dto.SignInOptions {
	t.Helper()
	path := "/api/v1/auth/sign-in-options"
	if slug != "" {
		path += "?tenant=" + url.QueryEscape(slug)
	}
	rec := rig.get(path, cookies...)
	var o dto.SignInOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
	}
	return o
}

// bindingCookie is the binding cookie a start set, or nil.
func bindingCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == signInBindingCookie && c.MaxAge > 0 {
			return c
		}
	}
	return nil
}

const plainStart = "/api/v1/auth/sign-in/start?source=acme"

// A tenant's page starts a sign-in as its own: the entry's URL names the
// tenant, the connector's start gets the slug beside a handle that covers it,
// and a refused completion comes back to that page. The default tenant's page,
// by either address, and a link that names no tenant start as they always
// did, with nothing about a tenant in the URL or the cookie.
func TestAConnectorSignInKeepsTheTenantsPage(t *testing.T) {
	var source, handle string
	rig := newSignInPageRig(t, fakeRedeemer{source: &source, handle: &handle}, nil)
	if got := rig.options(t, "second").Entries[0].URL; got != plainStart+"&tenant=second" {
		t.Fatalf("the entry on second's page = %q", got)
	}
	for _, slug := range []string{"", "default"} {
		if got := rig.options(t, slug).Entries[0].URL; got != plainStart {
			t.Fatalf("the entry on the default tenant's page %q = %q", slug, got)
		}
	}

	for _, c := range []struct{ start, slug, landing string }{
		{plainStart + "&tenant=second", "second", "/t/second/login"},
		{plainStart, "", "/login"},
		{plainStart + "&tenant=default", "", "/login"},
		{plainStart + "&tenant=", "", "/login"},
	} {
		rec := rig.get(c.start)
		to, err := url.Parse(rec.Header().Get("Location"))
		if err != nil || rec.Code != http.StatusFound || to.Path != "/api/v1/x/fake/start" {
			t.Fatalf("%s = %d %q", c.start, rec.Code, rec.Header().Get("Location"))
		}
		if to.Query().Get("tenant") != c.slug || to.Query().Has("tenant") != (c.slug != "") || len(to.Query().Get("handle")) != 64 {
			t.Fatalf("%s sent the connector %q", c.start, to.RawQuery)
		}
		cookie := bindingCookie(rec)
		if dots := strings.Count(cookie.Value, "."); (c.slug == "" && dots != 1) || (c.slug != "" && !strings.HasSuffix(cookie.Value, "."+c.slug)) {
			t.Fatalf("%s bound the browser with %q", c.start, cookie.Value)
		}
		done := rig.get("/api/v1/auth/complete?ticket=t", cookie)
		if done.Code != http.StatusFound || done.Header().Get("Location") != c.landing {
			t.Fatalf("%s: a refused completion = %d %q, want %s", c.start, done.Code, done.Header().Get("Location"), c.landing)
		}
		if source != "acme" || handle != to.Query().Get("handle") {
			t.Fatalf("%s: the completion redeemed for %q %q, the connector got %q", c.start, source, handle, to.Query().Get("handle"))
		}
		// The page shows the refusal and stays where it is.
		if o := rig.options(t, c.slug, refusalCookie(done)); o.Refusal == nil || o.Refusal.Code != messages.ErrorIdentityTicketInvalid || o.ReturnPath != "" {
			t.Fatalf("%s: the page shows %+v and returns to %q", c.start, o.Refusal, o.ReturnPath)
		}
	}

	// The slug is part of what the handle was made from: a browser cannot
	// move its sign-in to another page, and a page nobody has is /login.
	rec := rig.get(plainStart + "&tenant=second")
	moved := *bindingCookie(rec)
	moved.Value = strings.TrimSuffix(moved.Value, "second") + "//evil"
	done := rig.get("/api/v1/auth/complete?ticket=t", &moved)
	if done.Header().Get("Location") != "/login" || strings.Contains(rec.Header().Get("Location"), handle) {
		t.Fatalf("a binding with a made-up page landed on %q", done.Header().Get("Location"))
	}
}

// A server from before tenants' pages reads the binding cookie up to its
// first dot; it derives the handle this one gave the connector, so a sign-in
// that began here completes there while a cluster is upgraded.
func TestAConnectorSignInFromATenantsPageRedeemsOnAnOlderMember(t *testing.T) {
	rig := newSignInPageRig(t, fakeRedeemer{}, nil)
	rec := rig.get(plainStart + "&tenant=second")
	source, rest, _ := strings.Cut(bindingCookie(rec).Value, ".")
	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	a := &apiHandlers{d: Deps{Extensions: ExtensionDeps{Accounts: fakeRedeemer{}}}}
	if got := a.signInHandle(source, rest); got != to.Query().Get("handle") {
		t.Fatalf("an older member derives %q, the connector got %q", got, to.Query().Get("handle"))
	}
}

// A start that cannot go on comes back to the page it names; a slug no tenant
// has, or two of them, is refused before the connector hears of it, on
// /login, and is not counted as a failed sign-in of the source.
func TestAConnectorSignInRefusedAtItsStartLandsOnItsPage(t *testing.T) {
	rig := newSignInPageRig(t, fakeRedeemer{}, nil)
	for _, c := range []struct{ start, landing, page string }{
		{"/api/v1/auth/sign-in/start?source=beta&tenant=second", "/t/second/login", "second"},
		{"/api/v1/auth/sign-in/start?source=beta", "/login", ""},
		{plainStart + "&tenant=nowhere", "/login", ""},
		{plainStart + "&tenant=second&tenant=default", "/login", ""},
		{plainStart + "&tenant=//evil.example.com", "/login", ""},
	} {
		rec := rig.get(c.start)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != c.landing || bindingCookie(rec) != nil {
			t.Fatalf("%s = %d %q, binding %v", c.start, rec.Code, rec.Header().Get("Location"), bindingCookie(rec))
		}
		if o := rig.options(t, c.page, refusalCookie(rec)); o.Refusal == nil || o.Refusal.Code != messages.ErrorIdentitySourceUnavailable {
			t.Fatalf("%s: the page shows %+v", c.start, o.Refusal)
		}
	}
	// Tenants that cannot be read are the server's fault, not the link's.
	if err := rig.st.DB().Exec("ALTER TABLE tenants RENAME TO tenants_away").Error; err != nil {
		t.Fatal(err)
	}
	rec := rig.get(plainStart + "&tenant=second")
	if o := rig.options(t, "", refusalCookie(rec)); rec.Header().Get("Location") != "/login" || o.Refusal == nil || o.Refusal.Code != messages.ErrorServiceUnavailable {
		t.Fatalf("a start with unreadable tenants = %q, shows %+v", rec.Header().Get("Location"), o.Refusal)
	}
	// A sign-in that names no tenant reads none.
	if rec := rig.get(plainStart); bindingCookie(rec) == nil {
		t.Fatalf("a plain start with unreadable tenants = %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// A connector's callback does not get the binding cookie, so its refusal
// lands on /login; there the options name the tenant's page the sign-in began
// on, which shows the refusal. That happens once: after the tenant's page was
// served, /login stays put, and a reload of either page still shows the
// refusal. Opening /login on purpose stays on /login too:
// with only the binding of an abandoned sign-in, with a refusal that is not a
// callback's, after a sign-in that began on /login, or with a cookie naming a
// page nobody has.
func TestAConnectorSignInRefusedAtItsCallbackReturnsToItsPage(t *testing.T) {
	rig := newSignInPageRig(t, fakeRedeemer{}, nil)
	refuse := func() *http.Cookie {
		rec := httptest.NewRecorder()
		rig.finish(rec, httptestRequest(http.MethodGet, "/api/v1/x/fake/callback", ""), "acme", "",
			messages.ErrorIdentityNotProvisioned, map[string]any{"source": "acme"}, nil)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
			t.Fatalf("a refused callback = %d %q", rec.Code, rec.Header().Get("Location"))
		}
		return refusalCookie(rec)
	}
	fromSecond := bindingCookie(rig.get(plainStart + "&tenant=second"))
	refusal := refuse()
	for range 2 { // a page may ask twice
		if o := rig.options(t, "", fromSecond, refusal); o.ReturnPath != "/t/second/login" || o.Refusal == nil {
			t.Fatalf("/login after the refusal returns to %q, shows %+v", o.ReturnPath, o.Refusal)
		}
	}
	// Another tenant's page is not the return.
	if c := refusalCookie(rig.get("/api/v1/auth/sign-in-options?tenant=default", fromSecond, refusal)); c != nil {
		t.Fatalf("the default tenant's page rewrote the refusal: %+v", c)
	}
	if o := rig.options(t, "second", fromSecond, refusal); o.ReturnPath != "" || o.Refusal == nil || o.Refusal.Code != messages.ErrorIdentityNotProvisioned {
		t.Fatalf("second's page returns to %q, shows %+v", o.ReturnPath, o.Refusal)
	}

	// Serving second's page is the return. Only the refusal cookie changes,
	// never the binding, which may be another tab's new sign-in by now.
	served := rig.get("/api/v1/auth/sign-in-options?tenant=second", fromSecond, refusal)
	shown := refusalCookie(served)
	if shown == nil || len(served.Result().Cookies()) != 1 {
		t.Fatalf("second's page sets cookies %q, want the refusal alone", served.Header().Values("Set-Cookie"))
	}
	if shown.Path != refusal.Path || !shown.HttpOnly || shown.SameSite != refusal.SameSite || shown.MaxAge > refusal.MaxAge || shown.Expires.After(refusal.Expires) {
		t.Fatalf("the rewritten refusal cookie = %+v, was %+v", shown, refusal)
	}
	for _, page := range []string{"", "second"} { // /login on purpose, and a reload
		o := rig.options(t, page, fromSecond, shown)
		if o.ReturnPath != "" || o.Refusal == nil || o.Refusal.Code != messages.ErrorIdentityNotProvisioned || o.Refusal.Params["source"] != "acme" {
			t.Fatalf("after the return, page %q returns to %q, shows %+v", page, o.ReturnPath, o.Refusal)
		}
	}
	// The next refused callback returns again.
	if o := rig.options(t, "", fromSecond, refuse()); o.ReturnPath != "/t/second/login" {
		t.Fatalf("/login after another refusal returns to %q", o.ReturnPath)
	}

	expired := &http.Cookie{Name: signInRefusalCookie, Value: signedRefusal([]byte("r"),
		signInRefusalValue{Code: messages.ErrorIdentityNotProvisioned, Callback: true, Expires: time.Now().Add(-time.Second).Unix()})}
	forged := &http.Cookie{Name: signInRefusalCookie, Value: signedRefusal([]byte("k"),
		signInRefusalValue{Code: messages.ErrorIdentityNotProvisioned, Callback: true, Expires: time.Now().Add(time.Minute).Unix()})}
	atStart := refusalCookie(rig.get("/api/v1/auth/sign-in/start?source=beta"))
	fromLogin := bindingCookie(rig.get(plainStart))
	for name, cookies := range map[string][]*http.Cookie{
		"an abandoned sign-in":                  {fromSecond},
		"an expired refusal":                    {fromSecond, expired},
		"a refusal the server did not sign":     {fromSecond, forged},
		"a later start refused on /login":       {fromSecond, atStart},
		"a sign-in that began on /login":        {fromLogin, refusal},
		"a binding that names a made-up page":   {{Name: signInBindingCookie, Value: "acme.b./evil"}, refusal},
		"a binding that names no tenant's slug": {{Name: signInBindingCookie, Value: "acme.b.nowhere"}, refusal},
		"no binding":                            {refusal},
	} {
		if o := rig.options(t, "", cookies...); o.ReturnPath != "" {
			t.Errorf("%s: /login returns to %q", name, o.ReturnPath)
		}
	}
	body := rig.get("/api/v1/auth/sign-in-options", fromSecond, refusal).Body.String()
	if !strings.Contains(body, `"return_path":"/t/second/login"`) {
		t.Fatalf("the options on the wire = %s", body)
	}
}

// Each tenant's page lists the entries on it, and its password form and notice
// follow from those: where only local administrators use a password, the
// default tenant's page folds or shows the form as before, and another
// tenant's never has one, since local administrators are the default tenant's
// accounts. A source that is not on a page still starts from a link, and the
// page's slug is asked for each time, so a later narrowing takes effect.
func TestAConnectorSignInIsOfferedOnThePagesOfItsTenants(t *testing.T) {
	onPage := map[string]bool{"default": true, "second": true}
	narrowed := func(ext *ExtensionDeps) {
		ext.SignInOnPage = func(source, slug string) bool { return source == "acme" && onPage[slug] }
	}
	everyone := newSignInPageRig(t, fakeRedeemer{}, narrowed)
	locals := newSignInPageRig(t, fakeRedeemer{}, narrowed, auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin})
	type answer struct {
		entries      int
		form, notice string
	}
	check := func(step string, rig *signInPageRig, want map[string]answer) {
		t.Helper()
		for slug, w := range want {
			o := rig.options(t, slug)
			got := answer{entries: len(o.Entries), form: o.PasswordForm}
			if o.Notice != nil {
				got.notice = o.Notice.Code
			}
			if got != w {
				t.Fatalf("%s: page %q = %+v, want %+v", step, slug, got, w)
			}
		}
	}
	none := messages.ErrorIdentitySourcesNotConfigured
	check("on both", everyone, map[string]answer{"": {1, "shown", ""}, "default": {1, "shown", ""}, "second": {1, "shown", ""}})
	check("on both, local administrators", locals, map[string]answer{"": {1, "folded", ""}, "default": {1, "folded", ""}, "second": {1, "hidden", ""}})
	onPage["default"] = false
	check("second only", everyone, map[string]answer{"": {0, "shown", ""}, "default": {0, "shown", ""}, "second": {1, "shown", ""}})
	check("second only, local administrators", locals, map[string]answer{"": {0, "shown", none}, "second": {1, "hidden", ""}})
	onPage["default"], onPage["second"] = true, false
	check("the default tenant only, local administrators", locals, map[string]answer{"": {1, "folded", ""}, "second": {0, "hidden", none}})
	if o := locals.options(t, "second"); !strings.Contains(o.Notice.Message, "this sign-in page offers no identity source") {
		t.Fatalf("second's notice = %q", o.Notice.Message)
	}

	for _, start := range []string{plainStart, plainStart + "&tenant=second"} {
		onPage["default"] = false
		if rec := everyone.get(start); bindingCookie(rec) == nil {
			t.Fatalf("%s for a source on no page = %d %q", start, rec.Code, rec.Header().Get("Location"))
		}
	}

	// Offered on the page, but its feature is locked for now.
	src := &switchSource{}
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Locked}})
	withdrawn := newSignInPageRig(t, fakeRedeemer{}, func(ext *ExtensionDeps) {
		ext.Features = mustGate(t, src, featuregate.Feature{Key: "fake.things"})
		ext.Extensions = []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Feature: "fake.things", SignIn: true}}}}
		ext.SignInOnPage = func(_, slug string) bool { return slug == "second" }
	}, auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin})
	check("withdrawn", withdrawn, map[string]answer{"": {0, "shown", none}, "second": {0, "hidden", messages.ErrorIdentitySourcesUnavailable}})
}
