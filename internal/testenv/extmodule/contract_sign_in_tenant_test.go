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
