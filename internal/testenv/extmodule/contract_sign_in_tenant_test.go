// Signing in through a connector to a tenant the connector chooses.

package extmodule

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// branchTenant creates tenant 2, "branch".
func branchTenant(t *testing.T, e *testenv.Env) *store.TenantStore {
	t.Helper()
	if err := e.Store().DB().Create(&store.Tenant{ID: 2, Slug: "branch", Name: "Branch"}).Error; err != nil {
		t.Fatal(err)
	}
	return e.Store().InTenant(2)
}

// sessionTenant is the slug of the tenant c's session is in, "" without one.
func sessionTenant(t *testing.T, e *testenv.Env, c *http.Client) string {
	t.Helper()
	status, _, body := get(t, c, e.URL()+"/api/v1/auth/me")
	if status != http.StatusOK {
		return ""
	}
	var me struct {
		Tenant struct {
			Slug string `json:"slug"`
		} `json:"tenant"`
	}
	if err := json.Unmarshal([]byte(body), &me); err != nil {
		t.Fatal(err)
	}
	return me.Tenant.Slug
}

// A connector signs a person in to the tenant whose Accounts it finished
// with (ADR 0136 decisions 4 and 6): Accounts().In(tenant) creates and finds
// the account there, and the session is there. The same subject signing in
// to the default tenant is another account, and what a directory sync does
// in one tenant leaves the other's account alone.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestAConnectorSignsInToTheTenantItChooses
func TestAConnectorSignsInToTheTenantItChooses(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	branch := branchTenant(t, e)
	person := url.Values{"subject": {"corp:1"}, "username": {"erin"}}
	inBranch := url.Values{"subject": {"corp:1"}, "username": {"erin"}, "in": {"2"}}

	c, status, location := signInAs(t, e, inBranch)
	if status != http.StatusFound || location != "/" || sessionTenant(t, e, c) != "branch" {
		t.Fatalf("a sign-in to branch = %d %q, session in %q", status, location, sessionTenant(t, e, c))
	}
	if _, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the sign-in to branch linked an account of the default tenant: %v", err)
	}
	c, status, location = signInAs(t, e, person)
	if status != http.StatusFound || location != "/" || sessionTenant(t, e, c) != "default" {
		t.Fatalf("a sign-in without a tenant = %d %q, session in %q", status, location, sessionTenant(t, e, c))
	}
	first, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:1")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := branch.LinkedAccount("acme", "corp:1")
	if err != nil || second.ID == first.ID || second.TenantID != 2 || second.Role != "user" {
		t.Fatalf("branch's erin = %+v %v, the default tenant's %+v", second, err, first)
	}

	// A sync in branch: its list, its new member and its leaver are branch's.
	acc := m.accounts.In(2)
	if _, err := acc.Upsert("acme", "corp:2", accounts.Profile{Username: "frank"}); err != nil {
		t.Fatal(err)
	}
	if page, _, err := acc.List("acme", 0, 10); err != nil || len(page) != 2 || page[0].UserID != second.ID {
		t.Fatalf("branch's accounts = %+v %v", page, err)
	}
	if page, _, err := m.accounts.List("acme", 0, 10); err != nil || len(page) != 1 || page[0].UserID != first.ID {
		t.Fatalf("the default tenant's accounts = %+v %v", page, err)
	}
	if err := acc.Disable("acme", "corp:1"); err != nil {
		t.Fatal(err)
	}
	c, status, location = signInAs(t, e, inBranch)
	if code, _ := refusalOf(t, e, c); status != http.StatusFound || location != "/login" || code != messages.ErrorUserDisabled {
		t.Fatalf("branch's disabled erin = %d %q %q", status, location, code)
	}
	if c, _, _ = signInAs(t, e, person); sessionTenant(t, e, c) != "default" {
		t.Fatal("disabling branch's erin kept the default tenant's out")
	}
}

// Nobody signs in to a tenant that is disabled or does not exist, and
// neither gains an account: a new person and a linked one are told
// TENANT_DISABLED, the first by the refused creation and the second by the
// redemption; an id no tenant has is the connector's fault, which the page
// shows as SERVICE_UNAVAILABLE. A sync can still disable who left a disabled
// tenant.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestAConnectorCannotSignInToAClosedOrMissingTenant
func TestAConnectorCannotSignInToAClosedOrMissingTenant(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	branch := branchTenant(t, e)
	if _, err := m.accounts.In(2).Upsert("acme", "corp:1", accounts.Profile{Username: "erin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	count := func() (n int64) {
		t.Helper()
		if err := e.Store().DB().Raw("SELECT count(*) FROM users").Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	for _, c := range []struct {
		name, in, subject, code string
	}{
		{"a new person in a disabled tenant", "2", "corp:2", messages.ErrorTenantDisabled},
		{"a linked person in a disabled tenant", "2", "corp:1", messages.ErrorTenantDisabled},
		{"an id no tenant has", "9", "corp:2", messages.ErrorServiceUnavailable},
		{"the id 0", "0", "corp:2", messages.ErrorServiceUnavailable},
	} {
		b, status, location := signInAs(t, e, url.Values{"in": {c.in}, "subject": {c.subject}, "username": {"frank"}})
		if code, _ := refusalOf(t, e, b); status != http.StatusFound || !strings.HasSuffix(location, "/login") || code != c.code {
			t.Fatalf("%s = %d %q %q, want %s", c.name, status, location, code, c.code)
		}
		if signedIn(t, e, b) {
			t.Fatalf("%s opened a session", c.name)
		}
	}
	for tenant, want := range map[uint]string{2: messages.ErrorTenantDisabled, 9: messages.ErrorTenantNotFound, 0: messages.ErrorTenantNotFound} {
		var pe *messages.ProductError
		if _, err := m.accounts.In(tenant).Upsert("acme", "corp:3", accounts.Profile{Username: "gina"}); !errors.As(err, &pe) || pe.Code() != want {
			t.Fatalf("a sync that creates in tenant %d = %v, want %s", tenant, err, want)
		}
	}
	if got := count(); got != before {
		t.Fatalf("accounts after the refusals = %d, want %d", got, before)
	}
	if err := m.accounts.In(2).Disable("acme", "corp:1"); err != nil {
		t.Fatalf("a sync that disables a leaver of a disabled tenant = %v", err)
	}
	if u, _, err := branch.LinkedAccount("acme", "corp:1"); err != nil || u.DisabledAt == nil {
		t.Fatalf("the leaver = %+v %v, want it disabled", u, err)
	}
}

// The page a sign-in begins on is a hint (ADR 0136 decision 4): the connector
// is told its slug, and the ticket decides the tenant. A sign-in from
// branch's page may end in the default tenant, and one from /login, or from a
// link that names no tenant, in branch. A refusal goes back to the page: at
// once from the completion, and through /login from the connector's callback.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestTheTicketDecidesTheTenantAndThePageGetsTheRefusal
func TestTheTicketDecidesTheTenantAndThePageGetsTheRefusal(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	branchTenant(t, e)
	const plain, fromBranch = "/api/v1/auth/sign-in/start?source=acme", "/api/v1/auth/sign-in/start?source=acme&tenant=branch"
	for _, c := range []struct {
		name, start, hint, session string
		person                     url.Values
	}{
		{"branch's page, branch", fromBranch, "branch", "branch", url.Values{"subject": {"corp:1"}, "username": {"erin"}, "in": {"2"}}},
		{"branch's page, the default tenant", fromBranch, "branch", "default", url.Values{"subject": {"corp:2"}, "username": {"frank"}}},
		{"no tenant named, branch", plain, "", "branch", url.Values{"subject": {"corp:3"}, "username": {"gina"}, "in": {"2"}}},
	} {
		b, status, location := signInFrom(t, e, c.start, c.person)
		if status != http.StatusFound || location != "/" || sessionTenant(t, e, b) != c.session || *m.lastTenant.Load() != c.hint {
			t.Fatalf("%s = %d %q, session in %q, hint %q", c.name, status, location, sessionTenant(t, e, b), *m.lastTenant.Load())
		}
	}

	if _, err := e.Store().DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	// erin's ticket is issued and refused at the completion.
	b, status, location := signInFrom(t, e, fromBranch, url.Values{"subject": {"corp:1"}, "username": {"erin"}, "in": {"2"}})
	if status != http.StatusFound || location != "/t/branch/login" {
		t.Fatalf("erin's refused completion = %d %q, want branch's page", status, location)
	}
	if code, back := pageOf(t, e, b, "?tenant=branch"); code != messages.ErrorTenantDisabled || back != "" {
		t.Fatalf("branch's page shows %q and returns to %q", code, back)
	}
	// The identity source refuses in the callback.
	b, status, location = signInFrom(t, e, fromBranch, url.Values{"refuse": {"1"}})
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("a refused callback = %d %q", status, location)
	}
	if code, back := pageOf(t, e, b, ""); code != messages.ErrorIdentitySignInFailed || back != "/t/branch/login" {
		t.Fatalf("/login shows %q and returns to %q, want branch's page", code, back)
	}
	if code, back := pageOf(t, e, b, "?tenant=branch"); code != messages.ErrorIdentitySignInFailed || back != "" {
		t.Fatalf("branch's page shows %q and returns to %q", code, back)
	}
	b, _, _ = signInFrom(t, e, plain, url.Values{"refuse": {"1"}})
	if code, back := pageOf(t, e, b, ""); code != messages.ErrorIdentitySignInFailed || back != "" {
		t.Fatalf("/login after its own refusal shows %q and returns to %q", code, back)
	}
}

// pageOf is the refusal code a sign-in page shows c and where it sends c
// back to; query names the page's tenant, "" for /login.
func pageOf(t *testing.T, e *testenv.Env, c *http.Client, query string) (refusal, returnPath string) {
	t.Helper()
	status, _, body := get(t, c, e.URL()+"/api/v1/auth/sign-in-options"+query)
	var o struct {
		Refusal struct {
			Code string `json:"code"`
		} `json:"refusal"`
		ReturnPath string `json:"return_path"`
	}
	if err := json.Unmarshal([]byte(body), &o); err != nil || status != http.StatusOK {
		t.Fatalf("sign-in options%s = %d %s", query, status, body)
	}
	return o.Refusal.Code, o.ReturnPath
}

// A module says on which tenants' sign-in pages its entry is, at any time
// (Host.SetSignInTenants): every page until it is called, then the pages of
// the slugs it named last, a tenant created afterwards included. It decides
// only for a source it declared, and a link still signs people in through a
// source that is on no page.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestAModuleNarrowsItsSignInEntryToTenants
func TestAModuleNarrowsItsSignInEntryToTenants(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	entry := func(query string) string {
		t.Helper()
		status, _, body := get(t, http.DefaultClient, e.URL()+"/api/v1/auth/sign-in-options"+query)
		var o struct {
			Entries []struct {
				URL string `json:"url"`
			} `json:"entries"`
		}
		if err := json.Unmarshal([]byte(body), &o); err != nil || status != http.StatusOK || len(o.Entries) > 1 {
			t.Fatalf("sign-in options%s = %d %s", query, status, body)
		}
		if len(o.Entries) == 0 {
			return ""
		}
		return o.Entries[0].URL
	}
	const plain = "/api/v1/auth/sign-in/start?source=acme"
	if err := m.host.SetSignInTenants("acme", "branch"); err != nil {
		t.Fatal(err)
	}
	if got := entry(""); got != "" {
		t.Fatalf("/login offers %q to a source of branch only", got)
	}
	branchTenant(t, e)
	if got := entry("?tenant=branch"); got != plain+"&tenant=branch" {
		t.Fatalf("branch's page, created after the narrowing, offers %q", got)
	}
	if err := m.host.SetSignInTenants("acme", store.DefaultTenantSlug); err != nil {
		t.Fatal(err)
	}
	if login, branch := entry(""), entry("?tenant=branch"); login != plain || branch != "" {
		t.Fatalf("narrowed to the default tenant: /login offers %q, branch's page %q", login, branch)
	}
	var pe *messages.ProductError
	if err := m.host.SetSignInTenants("other", "branch"); !errors.As(err, &pe) || pe.Code() != messages.ErrorIdentitySourceConflict {
		t.Fatalf("narrowing a source the module did not declare = %v", err)
	}
	if err := m.host.SetSignInTenants("acme"); err != nil {
		t.Fatal(err)
	}
	if login, branch := entry(""), entry("?tenant=branch"); login != "" || branch != "" {
		t.Fatalf("on no page: /login offers %q, branch's page %q", login, branch)
	}
	c, status, location := signInFrom(t, e, plain, url.Values{"subject": {"corp:1"}, "username": {"erin"}, "in": {"2"}})
	if status != http.StatusFound || location != "/" || sessionTenant(t, e, c) != "branch" {
		t.Fatalf("a link to a source on no page = %d %q, session in %q", status, location, sessionTenant(t, e, c))
	}
}
