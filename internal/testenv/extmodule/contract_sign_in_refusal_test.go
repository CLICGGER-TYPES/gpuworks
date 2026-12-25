// What the sign-in page shows when a connector or the core refuses a
// sign-in, and who may refuse.

package extmodule

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// A connector that asks for a username another account has gets
// IDENTITY_USERNAME_TAKEN naming it, from a sign-in and from a directory
// sync, and nothing is created.
func TestATakenUsernameIsRefusedWithTheName(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	handle := strings.Repeat("a", 64)
	for name, call := range map[string]func() error{
		"sign-in": func() error {
			_, err := m.accounts.SignIn("acme", "corp:8", accounts.Profile{Username: "admin"}, handle)
			return err
		},
		"upsert": func() error {
			_, err := m.accounts.Upsert("acme", "corp:8", accounts.Profile{Username: "admin"})
			return err
		},
	} {
		var pe *messages.ProductError
		if err := call(); !errors.As(err, &pe) || pe.Code() != messages.ErrorIdentityUsernameTaken || pe.Params()["username"] != "admin" {
			t.Fatalf("%s with a taken username = %v", name, err)
		}
	}
	if _, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:8"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused account left a link: %v", err)
	}
}

// A connector's callback ends in CompleteSignIn or RefuseSignIn, and the
// sign-in page shows what it refused with: a taken username names it, and a
// refusal at the identity source names the entry's label.
func TestTheSignInPageShowsAConnectorsRefusalWithItsParams(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	via := func(set func(q url.Values)) *http.Client {
		c := browser(t)
		c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
			if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
				q := req.URL.Query()
				set(q)
				req.URL.RawQuery = q.Encode()
			}
			if req.URL.Path == "/" || req.URL.Path == "/login" {
				return http.ErrUseLastResponse
			}
			return nil
		}
		return c
	}
	c := via(func(q url.Values) { q.Set("subject", "corp:8"); q.Set("username", "admin") })
	if status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/login" {
		t.Fatalf("a taken username = %d %q", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorIdentityUsernameTaken || params["username"] != "admin" {
		t.Fatalf("the sign-in page shows %q %v for a taken username", code, params)
	}

	c = via(func(q url.Values) { q.Set("refuse", "1") })
	if status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/login" {
		t.Fatalf("a refusal at the identity source = %d %q", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorIdentitySignInFailed || params["label"] != "Acme ID" || params["source"] != "acme" {
		t.Fatalf("the sign-in page shows %q %v for a refusal at the identity source", code, params)
	}
	// A new sign-in clears it.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if status, _, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound {
		t.Fatalf("a new start = %d", status)
	}
	if code, _ := refusalOf(t, e, c); code != "" {
		t.Fatalf("the sign-in page still shows %q after a new start", code)
	}
}

// A module refuses a sign-in only for a source it declared: refusing for
// another module's source is logged and shown as SERVICE_UNAVAILABLE, never as
// the other entry's IDENTITY_SIGN_IN_FAILED with its label.
func TestAModuleCannotRefuseAnotherModulesSource(t *testing.T) {
	first := newFakeIdentity("fakeid", "acme")
	second := newFakeIdentity("otherid", "beta")
	second.sharesFeatures = true
	e := testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{first, second}}
	})
	c := browser(t)
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("refuse", "1")
			q.Set("refuse_as", "beta")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	if status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/login" {
		t.Fatalf("a refusal for another module's source = %d %q", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorServiceUnavailable || len(params) != 0 {
		t.Fatalf("the sign-in page shows %q %v for a refusal of another module's source", code, params)
	}
}

// While the platform is locked or read-only, a connector's sign-in still works
// end to end through the real server: the core's start, the connector's start
// GET and its callback POST are served, since they are marked SignIn, and a
// browser signs in; the module's public POST that is not SignIn is refused
// with the limit's code.
func TestAConnectorSignsInWhileThePlatformIsLimited(t *testing.T) {
	m := newFakeIdentity("fakeid")
	// Another module limits the server: the limiting module's own namespace
	// is served under any limit, so the connector must not be it.
	limiter := newFakeLimiter(featuregate.Full)
	e := testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{m, &platformOwner{limiter: limiter}}}
	})
	post := func(path string) (int, string) {
		resp, err := http.Post(e.URL()+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(body))
	}
	for _, c := range []struct {
		access featuregate.Access
		code   string
	}{
		{featuregate.Locked, messages.ErrorPlatformLocked},
		{featuregate.ReadOnly, messages.ErrorPlatformReadOnly},
	} {
		limiter.set(api.PlatformLimit{Access: c.access})
		if status, body := post("/api/v1/x/fakeid/callback"); status != http.StatusNoContent {
			t.Fatalf("%s: the connector's SignIn callback = %d %s", c.access, status, body)
		}
		if status, body := post("/api/v1/x/fakeid/hook"); status != http.StatusForbidden || !strings.Contains(body, c.code) {
			t.Fatalf("%s: a public write that is not SignIn = %d %s, want 403 %s", c.access, status, body, c.code)
		}
		b := browser(t)
		b.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
			if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
				q := req.URL.Query()
				q.Set("subject", "corp:"+c.access.String())
				q.Set("username", "user-"+c.access.String())
				req.URL.RawQuery = q.Encode()
			}
			if req.URL.Path == "/" || req.URL.Path == "/login" {
				return http.ErrUseLastResponse
			}
			return nil
		}
		if status, location, body := get(t, b, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/" {
			t.Fatalf("%s: sign-in ended at %d %q %s, want the console", c.access, status, location, body)
		}
		if !signedIn(t, e, b) {
			t.Fatalf("%s: the browser has no session after signing in", c.access)
		}
	}
}

// platformOwner is a module that only limits the server, with the limiter a
// test switches.
type platformOwner struct{ limiter *fakeLimiter }

func (*platformOwner) Name() string { return "limits" }

func (o *platformOwner) Init(_ context.Context, h *app.Host) error {
	return h.LimitPlatform(o.limiter)
}
