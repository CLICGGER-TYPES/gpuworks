package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestPasswordSignIn|TestSignInOptions.*Tenant|TestFailedSignIns' ./internal/server/api/

// loginFrom signs in from the client address ip with body, carrying no
// credential.
func loginFrom(rig *tenantsRig, ip, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":4321"
	rec := httptest.NewRecorder()
	rig.router.ServeHTTP(rec, req)
	return rec
}

// sessionOf is the session cookie a sign-in answered with.
func sessionOf(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == managementCookie && c.Value != "" {
			return c
		}
	}
	t.Fatalf("the sign-in set no session cookie: %d %s", rec.Code, rec.Body)
	return nil
}

const (
	bossPassword       = "second-boss-password-2026"
	invalidCredentials = `{"code":"INVALID_CREDENTIALS","error":"invalid username or password"}` + "\n"
)

// A password sign-in signs in to the tenant its page names by slug, the
// default tenant without one, and /auth/me says which tenant the session
// is in. An account is found only in that tenant, and a slug no tenant has
// is answered exactly as a wrong password, so the sign-in tells nobody
// whether the tenant exists (ADR 0136 decision 3.1).
func TestPasswordSignInReachesTheTenantItsPageNames(t *testing.T) {
	rig := newTenantsRig(t)
	for _, c := range []struct {
		body, me string
	}{
		{`{"username":"boss","password":"` + bossPassword + `","tenant":"second"}`, `"username":"boss",`},
		{`{"username":" boss ","password":"` + bossPassword + `","tenant":"second"}`, `"username":"boss",`},
		{`{"username":"admin","password":"gpuworks-test-password-2026"}`, `"username":"admin",`},
		{`{"username":"admin","password":"gpuworks-test-password-2026","tenant":""}`, `"username":"admin",`},
		{`{"username":"admin","password":"gpuworks-test-password-2026","tenant":"default"}`, `"username":"admin",`},
	} {
		rec := loginFrom(rig, "198.51.100.20", c.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", c.body, rec.Code, rec.Body)
		}
		code, me := rig.do(http.MethodGet, "/api/v1/auth/me", sessionOf(t, rec), "")
		wantTenant := `"tenant":{"id":1,"slug":"default","name":"Default","sign_in_path":"/login"}}`
		if strings.Contains(c.body, `"second"`) {
			wantTenant = `"tenant":{"id":2,"slug":"second","name":"Second","sign_in_path":"/t/second/login"}}`
		}
		if code != http.StatusOK || !strings.Contains(me, c.me) || !strings.HasSuffix(me, wantTenant+"\n") {
			t.Fatalf("/auth/me after %s = %d %s, want %s and %s", c.body, code, me, c.me, wantTenant)
		}
	}

	for name, body := range map[string]string{
		"another tenant's account on /login":  `{"username":"boss","password":"` + bossPassword + `"}`,
		"the default tenant's account on /t/": `{"username":"admin","password":"gpuworks-test-password-2026","tenant":"second"}`,
		"a wrong password":                    `{"username":"boss","password":"wrong-password-2026","tenant":"second"}`,
		"a slug no tenant has":                `{"username":"boss","password":"` + bossPassword + `","tenant":"nowhere"}`,
		"an upper-case slug":                  `{"username":"boss","password":"` + bossPassword + `","tenant":"Second"}`,
	} {
		rec := loginFrom(rig, "198.51.100.21", body)
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != invalidCredentials || len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s = %d %s %v, want 401 %s", name, rec.Code, rec.Body, rec.Result().Cookies(), invalidCredentials)
		}
	}
	if rec := loginFrom(rig, "198.51.100.22", `{"username":"boss","password":"x","tenant":2}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("a tenant that is no slug = %d %s", rec.Code, rec.Body)
	}
}

// Failed sign-ins count against the account in its tenant: guesses at
// one tenant's account slow neither the default tenant's account of the
// same name nor anyone else, and they slow the same account's password
// change, which counts against the same account. Guesses under a slug no
// tenant has count against that slug only.
func TestFailedSignInsToOneTenantDoNotThrottleAnother(t *testing.T) {
	rig := newTenantsRig(t)
	boss := sessionOf(t, loginFrom(rig, "198.51.100.30", `{"username":"boss","password":"`+bossPassword+`","tenant":"second"}`))
	throttle := func(ip, body string) {
		t.Helper()
		for range loginFailureAllowance + 2 {
			switch rec := loginFrom(rig, ip, body); rec.Code {
			case http.StatusTooManyRequests:
				return
			case http.StatusUnauthorized:
			default:
				t.Fatalf("%s = %d %s", body, rec.Code, rec.Body)
			}
		}
		t.Fatalf("%s was never throttled", body)
	}
	throttle("198.51.100.31", `{"username":"admin","password":"wrong-password-2026","tenant":"second"}`)
	throttle("198.51.100.32", `{"username":"admin","password":"wrong-password-2026","tenant":"nowhere"}`)
	if rec := loginFrom(rig, "198.51.100.33", `{"username":"admin","password":"gpuworks-test-password-2026"}`); rec.Code != http.StatusOK {
		t.Fatalf("the default tenant's admin after guesses at other tenants' = %d %s", rec.Code, rec.Body)
	}

	throttle("198.51.100.34", `{"username":"boss","password":"wrong-password-2026","tenant":"second"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password",
		strings.NewReader(`{"current_password":"wrong-password-2026","new_password":"another-password-2026"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.35:4321"
	req.AddCookie(boss)
	rec := httptest.NewRecorder()
	rig.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("boss's password change after guesses at its sign-in = %d %s, want 429", rec.Code, rec.Body)
	}
	if rec := loginFrom(rig, "198.51.100.36", `{"username":"boss","password":"`+bossPassword+`"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("boss on /login = %d %s, want 401", rec.Code, rec.Body)
	}
}

// The sign-in page asks for its options with the slug of its path: the
// answer names the tenant; the default tenant's /login names none. A slug
// no tenant has is 404, so knowing a slug shows the tenant's name and
// nothing lists them.
func TestSignInOptionsNameTheTenantOfThePage(t *testing.T) {
	rig := newTenantsRig(t)
	anonymous := &http.Cookie{Name: "unrelated", Value: "x"}
	const options = `{"local_password":"all","password_form":"shown","entries":[]`
	for _, c := range []struct {
		path   string
		status int
		want   string
	}{
		{"/api/v1/auth/sign-in-options", http.StatusOK, options + `}`},
		{"/api/v1/auth/sign-in-options?tenant=second", http.StatusOK, options + `,"tenant":{"slug":"second","name":"Second"}}`},
		{"/api/v1/auth/sign-in-options?tenant=default", http.StatusOK, options + `,"tenant":{"slug":"default","name":"Default"}}`},
		{"/api/v1/auth/sign-in-options?tenant=nowhere", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this slug","params":{"slug":"nowhere"}}`},
		{"/api/v1/auth/sign-in-options?tenant=", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this slug","params":{"slug":""}}`},
		{"/api/v1/auth/sign-in-options?tenant=second&tenant=default", http.StatusBadRequest, `{"code":"FIELD_INVALID","error":"tenant must be given once","params":{"field":"tenant"}}`},
	} {
		code, got := rig.do(http.MethodGet, c.path, anonymous, "")
		if code != c.status || got != c.want+"\n" {
			t.Errorf("GET %s = %d %s, want %d %s", c.path, code, got, c.status, c.want)
		}
	}
	if code, _ := rig.do(http.MethodPost, "/api/v1/auth/sign-in-options?tenant=second", anonymous, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST sign-in-options = %d, want 405", code)
	}

	// An installation with only the default tenant that can create no other
	// names no tenant (ADR 0136 decision 11.10): its default tenant's page
	// answers as /login does, and a slug no tenant has is still 404.
	single := newTenantsRigWith(t, tenantsRigSetup{})
	for _, c := range []struct {
		path   string
		status int
		want   string
	}{
		{"/api/v1/auth/sign-in-options?tenant=default", http.StatusOK, options + `}`},
		{"/api/v1/auth/sign-in-options?tenant=nowhere", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this slug","params":{"slug":"nowhere"}}`},
	} {
		code, got := single.do(http.MethodGet, c.path, anonymous, "")
		if code != c.status || got != c.want+"\n" {
			t.Errorf("only the default tenant: GET %s = %d %s, want %d %s", c.path, code, got, c.status, c.want)
		}
	}

	// Another tenant's page is itself proof that tenants are in use, so it
	// does not read whether one exists: that read has not run (and latched)
	// when a later manifest finds the tenants unreadable and names none.
	two := newTenantsRigWith(t, tenantsRigSetup{second: true})
	if code, got := two.do(http.MethodGet, "/api/v1/auth/sign-in-options?tenant=second", anonymous, ""); code != http.StatusOK || got != options+`,"tenant":{"slug":"second","name":"Second"}}`+"\n" {
		t.Fatalf("another tenant's sign-in options = %d %s", code, got)
	}
	if err := two.st.DB().Exec("ALTER TABLE tenants RENAME TO tenants_away").Error; err != nil {
		t.Fatal(err)
	}
	if code, got := two.do(http.MethodGet, "/api/v1/console/manifest", two.admin, ""); code != http.StatusOK || strings.Contains(got, "tenant_shown") {
		t.Fatalf("the manifest after another tenant's sign-in page = %d %s, want no tenant_shown", code, got)
	}
}

// A sign-in under a slug no tenant has does the password work of one under
// an unknown username in a tenant that exists, and of a wrong password: each
// hashes the password once, so the time a refusal takes tells nobody
// whether the tenant or the account exists. The count, not the clock, is
// what is pinned.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestEveryRefusedSignInHashesThePasswordOnce' ./internal/server/api/
func TestEveryRefusedSignInHashesThePasswordOnce(t *testing.T) {
	rig := newTenantsRig(t)
	for i, c := range []struct{ name, body string }{
		{"a slug no tenant has", `{"username":"boss","password":"` + bossPassword + `","tenant":"nowhere"}`},
		{"an unknown username in a tenant", `{"username":"nobody","password":"` + bossPassword + `","tenant":"second"}`},
		{"an unknown username in the default tenant", `{"username":"nobody","password":"` + bossPassword + `"}`},
		{"a wrong password", `{"username":"boss","password":"wrong-password-2026","tenant":"second"}`},
	} {
		before := auth.PasswordChecks()
		rec := loginFrom(rig, fmt.Sprintf("198.51.100.%d", 40+i), c.body)
		if checks := auth.PasswordChecks() - before; checks != 1 {
			t.Errorf("%s hashed the password %d times, want once", c.name, checks)
		}
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != invalidCredentials {
			t.Errorf("%s = %d %s, want 401 %s", c.name, rec.Code, rec.Body, invalidCredentials)
		}
	}
}
