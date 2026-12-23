package extmodule

import (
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

// signInAs is a browser that signs in through the fake connector's start
// route as subject with the profile the query gives; it answers the status
// and Location the sign-in ended with.
func signInAs(t *testing.T, e *testenv.Env, extra url.Values) (*http.Client, int, string) {
	t.Helper()
	return signInFrom(t, e, "/api/v1/auth/sign-in/start?source=acme", extra)
}

// signInFrom is signInAs for a browser that opens the start URL start, which
// may name a tenant; it stops at the console or at any tenant's sign-in page.
func signInFrom(t *testing.T, e *testenv.Env, start string, extra url.Values) (*http.Client, int, string) {
	t.Helper()
	c := browser(t)
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			for k, v := range extra {
				q[k] = v
			}
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || strings.HasSuffix(req.URL.Path, "/login") {
			return http.ErrUseLastResponse
		}
		return nil
	}
	status, location, _ := get(t, c, e.URL()+start)
	return c, status, location
}

// A connector names the people of its source (ADR 0135 decision 3): the
// display name of its profile is stored, trimmed, when the core creates the
// account at a sign-in; a later sign-in never changes it; a sync changes it
// and an empty one clears it; the paged read answers it; an administrator's
// is kept through a sync that names it otherwise, without failing it, and a
// display name outside the rule is EXTERNAL_IDENTITY_INVALID with nothing
// written.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestAConnectorSetsTheDisplayName
func TestAConnectorSetsTheDisplayName(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	isCode := func(err error, code string) bool {
		var pe *messages.ProductError
		return errors.As(err, &pe) && pe.Code() == code
	}
	displayNameOf := func(subject string) string {
		t.Helper()
		u, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", subject)
		if err != nil {
			t.Fatalf("account of %s: %v", subject, err)
		}
		return u.DisplayName
	}

	c, status, location := signInAs(t, e, url.Values{"subject": {"corp:7"}, "username": {"erin"}, "display_name": {"  Erin Example "}})
	if status != http.StatusFound || location != "/" || !signedIn(t, e, c) {
		t.Fatalf("a first sign-in = %d %q", status, location)
	}
	if got := displayNameOf("corp:7"); got != "Erin Example" {
		t.Fatalf("display name after the first sign-in = %q, want the trimmed profile's", got)
	}
	if _, status, location = signInAs(t, e, url.Values{"subject": {"corp:7"}, "username": {"erin"}, "display_name": {"Someone Else"}}); status != http.StatusFound || location != "/" {
		t.Fatalf("a second sign-in = %d %q", status, location)
	}
	if got := displayNameOf("corp:7"); got != "Erin Example" {
		t.Fatalf("a sign-in changed the display name to %q", got)
	}

	acc := m.accounts
	got, err := acc.Upsert("acme", "corp:7", accounts.Profile{Username: "erin", DisplayName: "Erin E."})
	if err != nil || got.DisplayName != "Erin E." || displayNameOf("corp:7") != "Erin E." {
		t.Fatalf("a sync with a new display name = %+v, %v; stored %q", got, err, displayNameOf("corp:7"))
	}
	page, _, err := acc.List("acme", 0, 10)
	if err != nil || len(page) != 1 || page[0].DisplayName != "Erin E." || page[0].Username != "erin" {
		t.Fatalf("list = %+v, %v", page, err)
	}
	if _, err := acc.Upsert("acme", "corp:7", accounts.Profile{Username: "erin"}); err != nil || displayNameOf("corp:7") != "" {
		t.Fatalf("a sync without a display name = %v; stored %q, want it cleared", err, displayNameOf("corp:7"))
	}
	if _, err := acc.Upsert("acme", "corp:7", accounts.Profile{Username: "erin", DisplayName: "E\x1b[31m"}); !isCode(err, messages.ErrorExternalIdentityInvalid) {
		t.Fatalf("a display name with a control character = %v", err)
	}
	if _, err := acc.Upsert("acme", "corp:8", accounts.Profile{Username: "frank", DisplayName: strings.Repeat("名", 129)}); !isCode(err, messages.ErrorExternalIdentityInvalid) {
		t.Fatalf("an overlong display name = %v", err)
	}
	if _, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:8"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused sync created an account: %v", err)
	}

	var admin store.User
	if err := e.Store().DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().LinkIdentity(admin.ID, "acme", "boss"); err != nil {
		t.Fatal(err)
	}
	// An administrator an administrator named keeps the name through a sync
	// that names it otherwise, and the sync does not fail.
	if _, err := e.Store().InTenant(store.DefaultTenantID).SetUserDisplayName(admin.ID, "Site Admin"); err != nil {
		t.Fatal(err)
	}
	got, err = acc.Upsert("acme", "boss", accounts.Profile{Username: "admin", DisplayName: "Not the admin"})
	if err != nil || !got.Protected || got.DisplayName != "Site Admin" {
		t.Fatalf("a sync naming an administrator = %+v, %v; want the stored name kept without failing", got, err)
	}
	if got := displayNameOf("boss"); got != "Site Admin" {
		t.Fatalf("the administrator's display name became %q", got)
	}
	if _, err := acc.Upsert("acme", "boss", accounts.Profile{Username: "admin.renamed", DisplayName: "Site Admin"}); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("a connector renaming an administrator = %v", err)
	}
	if _, err := e.Store().InTenant(store.DefaultTenantID).SetLinkedAccountDisplayName("acme", "boss", "Not the admin"); !errors.Is(err, store.ErrProtectedAccount) {
		t.Fatalf("the store's write for an administrator = %v, want ErrProtectedAccount", err)
	}
}
