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
)

// A connector that completes a sign-in without provisioning (ADR 0135
// decision 6) admits only an identity that is linked already. On a server
// that creates accounts (provision: auto, the default), an unlinked identity
// lands on the sign-in page with IDENTITY_NOT_PROVISIONED naming the source,
// and no account or link is written; Accounts().SignInWithoutProvisioning
// answers the same code. A linked account signs in, an administrator
// included, with its username and display name left as they are; a disabled
// or locked one is refused as CompleteSignIn refuses it. The default
// completion still creates accounts.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestASignInWithoutProvisioningRefusesAnUnlinkedIdentity
func TestASignInWithoutProvisioningRefusesAnUnlinkedIdentity(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	accountCount := func() int {
		t.Helper()
		users, err := e.Store().InTenant(store.DefaultTenantID).ListUsers()
		if err != nil {
			t.Fatal(err)
		}
		return len(users)
	}
	before := accountCount()

	c, status, location := signInAs(t, e, url.Values{"linked_only": {"1"}, "subject": {"stranger"}, "username": {"stranger"}, "display_name": {"Stranger"}})
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("an unlinked sign-in without provisioning = %d %q, want the sign-in page", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorIdentityNotProvisioned || params["source"] != "acme" {
		t.Fatalf("the sign-in page shows %q %v, want %s naming acme", code, params, messages.ErrorIdentityNotProvisioned)
	}
	if signedIn(t, e, c) {
		t.Fatal("the refused browser holds a session")
	}
	if _, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "stranger"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refused sign-in left a link: %v", err)
	}
	if got := accountCount(); got != before {
		t.Fatalf("accounts after the refused sign-in = %d, want %d", got, before)
	}
	var pe *messages.ProductError
	if _, err := m.accounts.SignInWithoutProvisioning("acme", "stranger", accounts.Profile{Username: "stranger"}, strings.Repeat("ab", 32)); !errors.As(err, &pe) ||
		pe.Code() != messages.ErrorIdentityNotProvisioned || pe.Params()["source"] != "acme" {
		t.Fatalf("Accounts().SignInWithoutProvisioning of an unlinked identity = %v", err)
	}

	// The same server creates the account through the default completion.
	if _, status, location = signInAs(t, e, url.Values{"subject": {"corp:7"}, "username": {"erin"}, "display_name": {"Erin"}}); status != http.StatusFound || location != "/" {
		t.Fatalf("a first sign-in through CompleteSignIn = %d %q", status, location)
	}
	if got := accountCount(); got != before+1 {
		t.Fatalf("accounts after CompleteSignIn = %d, want %d", got, before+1)
	}

	linkedOnly := url.Values{"linked_only": {"1"}, "subject": {"corp:7"}, "username": {"erin.renamed"}, "display_name": {"Someone Else"}}
	c, status, location = signInAs(t, e, linkedOnly)
	if status != http.StatusFound || location != "/" || !signedIn(t, e, c) {
		t.Fatalf("a linked sign-in without provisioning = %d %q", status, location)
	}
	u, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:7")
	if err != nil || u.Username != "erin" || u.DisplayName != "Erin" {
		t.Fatalf("the linked account after the sign-in = %+v, %v; want it unchanged", u, err)
	}

	for _, tc := range []struct {
		name        string
		apply, undo func() error
		code        string
	}{
		{"disabled", func() error { return m.accounts.Disable("acme", "corp:7") }, func() error { return m.accounts.Enable("acme", "corp:7") }, messages.ErrorUserDisabled},
		{"locked", func() error { return m.accounts.Lock("acme", "corp:7", nil, store.LockReasonSecurity) }, func() error { return m.accounts.Unlock("acme", "corp:7") }, messages.ErrorAccountLocked},
	} {
		if err := tc.apply(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		c, status, location = signInAs(t, e, linkedOnly)
		if code, _ := refusalOf(t, e, c); status != http.StatusFound || location != "/login" || code != tc.code {
			t.Fatalf("a %s account's sign-in without provisioning = %d %q %q, want %s", tc.name, status, location, code, tc.code)
		}
		if err := tc.undo(); err != nil {
			t.Fatal(err)
		}
	}

	var admin store.User
	if err := e.Store().DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().LinkIdentity(admin.ID, "acme", "boss"); err != nil {
		t.Fatal(err)
	}
	if c, status, location = signInAs(t, e, url.Values{"linked_only": {"1"}, "subject": {"boss"}, "username": {"admin"}}); status != http.StatusFound || location != "/" || !signedIn(t, e, c) {
		t.Fatalf("a linked administrator's sign-in without provisioning = %d %q", status, location)
	}
	if got := accountCount(); got != before+1 {
		t.Fatalf("accounts at the end = %d, want %d", got, before+1)
	}
}
