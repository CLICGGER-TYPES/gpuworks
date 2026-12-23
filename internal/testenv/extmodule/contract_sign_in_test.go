// Signing a browser in through a connector: the binding, the ticket and
// the completion.

package extmodule

import (
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// A browser that starts at the core signs in through the connector: the
// core binds the sign-in to it, the connector's ticket is bound to that
// binding, and the completion opens a session. The sign-in options list the
// entry while its feature is available and not while it is locked.
func TestAModuleSignsABrowserInThroughTheCore(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)

	status, _, body := get(t, http.DefaultClient, e.URL()+"/api/v1/auth/sign-in-options")
	want := `{"local_password":"all","password_form":"shown","entries":[{"source":"acme","label":"Acme ID","url":"/api/v1/auth/sign-in/start?source=acme"}]}`
	if status != http.StatusOK || strings.TrimSpace(body) != want {
		t.Fatalf("options = %d %s, want %s", status, body, want)
	}

	c := browser(t)
	start := e.URL() + "/api/v1/auth/sign-in/start?source=acme"
	// The fake connector reads subject and username from its query, so add
	// them to the start URL the core redirects to.
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "corp:42")
			q.Set("username", "alice")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	status, location, _ := get(t, c, start)
	if status != http.StatusFound || location != "/" {
		t.Fatalf("sign-in ended at %d %q, want the console", status, location)
	}
	if !signedIn(t, e, c) {
		t.Fatal("the browser has no session after signing in")
	}
	u, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:42")
	if err != nil || u.Username != "alice" || u.Role != "user" {
		t.Fatalf("account = %+v %v", u, err)
	}

	m.provide.Store(uint32(featuregate.Locked))
	status, _, body = get(t, http.DefaultClient, e.URL()+"/api/v1/auth/sign-in-options")
	if status != http.StatusOK || !strings.Contains(body, `"entries":[]`) {
		t.Fatalf("options with the feature locked = %d %s", status, body)
	}
	// A start the core cannot hand on goes back to the sign-in page, which
	// says why: the source by name when it is a known one.
	for _, tc := range []struct {
		name, url string
		params    map[string]any
	}{
		{"start with the feature locked", start, map[string]any{"source": "acme"}},
		{"start of an unknown source", e.URL() + "/api/v1/auth/sign-in/start?source=https://example.com", nil},
	} {
		c := browser(t)
		status, location, body := get(t, c, tc.url)
		if status != http.StatusFound || location != "/login" {
			t.Fatalf("%s = %d %q %s", tc.name, status, location, body)
		}
		if code, params := refusalOf(t, e, c); code != messages.ErrorIdentitySourceUnavailable || !reflect.DeepEqual(params, tc.params) {
			t.Fatalf("%s: the sign-in page shows %q %v", tc.name, code, params)
		}
	}
}

// A ticket an attacker obtained in their own browser does not sign a victim
// in: the victim's browser has no binding, or another one (login CSRF).
func TestATicketOnlyCompletesInTheBrowserThatStartedIt(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)

	attacker := browser(t)
	attacker.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "attacker")
			q.Set("username", "mallory")
			q.Set("hold", "1")
			req.URL.RawQuery = q.Encode()
		}
		return nil
	}
	if status, _, _ := get(t, attacker, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusNoContent {
		t.Fatalf("attacker's sign-in = %d", status)
	}
	ticketURL := *m.lastURL.Load()

	victim := browser(t)
	status, location, _ := get(t, victim, e.URL()+ticketURL)
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("victim without a binding = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, victim); code != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("victim's sign-in page shows %q", code)
	}
	if signedIn(t, e, victim) {
		t.Fatal("the victim was signed in to the attacker's account")
	}

	// A victim in the middle of their own sign-in has a binding of their
	// own; the attacker's ticket still does not match it. The first try
	// spent it, so issue a fresh one.
	if status, _, _ := get(t, attacker, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusNoContent {
		t.Fatalf("attacker's second sign-in = %d", status)
	}
	ticketURL = *m.lastURL.Load()
	victim.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "victim")
			q.Set("username", "victor")
			q.Set("hold", "1")
			req.URL.RawQuery = q.Encode()
		}
		return http.ErrUseLastResponse
	}
	// Following only the first redirect sets the victim's binding cookie.
	if status, _, _ := get(t, victim, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound {
		t.Fatalf("victim's own start = %d", status)
	}
	status, location, _ = get(t, victim, e.URL()+ticketURL)
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("victim with another binding = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, victim); code != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("victim's sign-in page shows %q", code)
	}
	if signedIn(t, e, victim) {
		t.Fatal("the victim was signed in to the attacker's account")
	}
}

// heldSignIn starts a sign-in through source in c with the connector holding
// the ticket, so c has the binding and the test decides when to complete.
func heldSignIn(t *testing.T, e *testenv.Env, c *http.Client, module, source, subject, username string) {
	t.Helper()
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/"+module+"/start") {
			q := req.URL.Query()
			q.Set("subject", subject)
			q.Set("username", username)
			q.Set("hold", "1")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	if status, _, body := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source="+source); status != http.StatusNoContent {
		t.Fatalf("held sign-in through %s = %d %s", source, status, body)
	}
}

// A ticket another connector obtained with the handle a browser was given for
// one source does not complete that browser's sign-in: the handle is the
// source's, and so is the ticket the browser may redeem.
func TestATicketOfAnotherSourceDoesNotCompleteASignIn(t *testing.T) {
	first := newFakeIdentity("fakeid", "acme")
	second := newFakeIdentity("otherid", "beta")
	second.sharesFeatures = true
	e := testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{first, second}}
	})
	victim := browser(t)
	heldSignIn(t, e, victim, "fakeid", "acme", "victim", "victor")
	handle := *first.lastHandle.Load()
	ticket, err := second.accounts.SignIn("beta", "attacker", accounts.Profile{Username: "mallory"}, handle)
	if err != nil {
		t.Fatal(err)
	}
	status, location, _ := get(t, victim, e.URL()+"/api/v1/auth/complete?ticket="+url.QueryEscape(ticket))
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("another source's ticket = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, victim); code != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("the sign-in page shows %q", code)
	}
	if signedIn(t, e, victim) {
		t.Fatal("the browser was signed in through a source it did not start with")
	}
}

// A ticket issued before the source's feature was locked, or before its
// account was disabled, does not open a session: each refusal lands on the
// sign-in page with its own code.
func TestACompletionRefusesAWithdrawnSourceAndADisabledAccount(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)

	c := browser(t)
	heldSignIn(t, e, c, "fakeid", "acme", "corp:5", "frank")
	m.provide.Store(uint32(featuregate.Locked))
	status, location, _ := get(t, c, e.URL()+*m.lastURL.Load())
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("completion after the feature was locked = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, c); code != messages.ErrorIdentitySourceUnavailable {
		t.Fatalf("the sign-in page shows %q after the feature was locked", code)
	}
	if signedIn(t, e, c) {
		t.Fatal("a withdrawn source opened a session")
	}
	var link store.UserIdentity
	if err := e.Store().DB().Where("source = ? AND subject = ?", "acme", "corp:5").First(&link).Error; err != nil || link.LastSignInAt != nil {
		t.Fatalf("a withdrawn source recorded a sign-in: %+v %v", link, err)
	}

	m.provide.Store(uint32(featuregate.Full))
	c = browser(t)
	heldSignIn(t, e, c, "fakeid", "acme", "corp:5", "frank")
	u, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().DisableUser(u.ID); err != nil {
		t.Fatal(err)
	}
	status, location, _ = get(t, c, e.URL()+*m.lastURL.Load())
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("completion for a disabled account = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, c); code != messages.ErrorUserDisabled {
		t.Fatalf("the sign-in page shows %q for a disabled account", code)
	}
	if signedIn(t, e, c) {
		t.Fatal("a disabled account opened a session")
	}
}

// A ticket carried into a browser without the binding (the reverse of login
// CSRF: a victim's ticket for a handle an attacker chose) is spent there: the
// browser that holds the binding can no longer redeem it.
func TestATicketPresentedWithoutTheBindingIsSpent(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	holder := browser(t)
	heldSignIn(t, e, holder, "fakeid", "acme", "corp:11", "gina")
	ticketURL := *m.lastURL.Load()

	stranger := browser(t)
	if status, location, _ := get(t, stranger, e.URL()+ticketURL); status != http.StatusFound || location != "/login" {
		t.Fatalf("the ticket without a binding = %d %q", status, location)
	}
	status, location, _ := get(t, holder, e.URL()+ticketURL)
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("the binding's own browser afterwards = %d %q, want the sign-in page", status, location)
	}
	if code, _ := refusalOf(t, e, holder); code != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("the sign-in page shows %q", code)
	}
	if signedIn(t, e, holder) {
		t.Fatal("a ticket presented elsewhere first still signed its browser in")
	}
}

// Concurrent first sign-ins of one new identity all sign in, to the one
// account the first of them created: the others' creates are refused because
// the identity or its username was taken meanwhile, and they read the link
// again instead of failing.
func TestConcurrentExternalSignUpsCreateOneAccount(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	handle := strings.Repeat("a", 64)
	const n = 8
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		go func() {
			<-start
			_, err := m.accounts.SignIn("acme", "corp:same", accounts.Profile{Username: "same"}, handle)
			errs <- err
		}()
	}
	close(start)
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("a concurrent first sign-in failed: %v", err)
		}
	}
	linked, _, err := e.Store().InTenant(store.DefaultTenantID).AccountsBySource("acme", 0, 10)
	if err != nil || len(linked) != 1 {
		t.Fatalf("accounts of the source = %+v %v, want one", linked, err)
	}
	var users int64
	if err := e.Store().DB().Model(&store.User{}).Where("username = ?", "same").Count(&users).Error; err != nil || users != 1 {
		t.Fatalf("users named same = %d %v, want 1", users, err)
	}
}
