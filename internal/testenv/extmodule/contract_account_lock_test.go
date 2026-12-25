package extmodule

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A compiled module locks and unlocks the accounts of its own source through
// Host.Accounts (ADR 0100 decision 6): never an administrator, even one an
// administrator linked to its source (IDENTITY_PROTECTED_USER), never with
// the admin reason (STATE_REASON_INVALID), never over a lock an
// administrator wrote, never in another module's source, and never with an
// end that has passed. A lock it writes refuses the
// account's sign-in through the module with ACCOUNT_LOCKED naming the
// reason, while the account's API key keeps working; unlocking lets it in
// again.
func TestAModuleLocksOnlyOrdinaryAccountsOfItsSource(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	var admin store.User
	if err := e.Store().DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().LinkIdentity(admin.ID, "acme", "boss"); err != nil {
		t.Fatal(err)
	}
	acc := m.accounts
	isCode := func(err error, code string) bool {
		var pe *messages.ProductError
		return errors.As(err, &pe) && pe.Code() == code
	}
	if err := acc.Lock("acme", "boss", nil, store.LockReasonSecurity); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("lock an administrator = %v", err)
	}
	if err := acc.Unlock("acme", "boss"); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("unlock an administrator = %v", err)
	}
	if got, err := e.Store().UserByID(admin.ID); err != nil || store.AccountStateOf(got, time.Now().UTC()).State != store.AccountEnabled {
		t.Fatalf("administrator after the refusals = %+v %v", got, err)
	}

	if _, err := acc.Upsert("acme", "corp:1", accounts.Profile{Username: "erin"}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Lock("acme", "corp:1", nil, store.LockReasonAdmin); !isCode(err, messages.ErrorStateReasonInvalid) {
		t.Fatalf("lock with the admin reason = %v", err)
	}
	if err := acc.Lock("acme", "corp:1", nil, "vacation"); !isCode(err, messages.ErrorStateReasonInvalid) {
		t.Fatalf("lock with a reason outside the set = %v", err)
	}
	past := time.Now().Add(-time.Minute)
	if err := acc.Lock("acme", "corp:1", &past, store.LockReasonPolicy); !isCode(err, messages.ErrorAccountLockUntilInvalid) {
		t.Fatalf("lock that ended already = %v", err)
	}
	if err := acc.Lock("other", "corp:1", nil, store.LockReasonPolicy); !isCode(err, messages.ErrorIdentitySourceConflict) {
		t.Fatalf("lock in a source the module does not own = %v", err)
	}
	if err := acc.Lock("acme", "nobody", nil, store.LockReasonPolicy); !isCode(err, messages.ErrorExternalIdentityNotFound) {
		t.Fatalf("lock an unlinked identity = %v", err)
	}
	erin, _, err := e.Store().InTenant(store.DefaultTenantID).LinkedAccount("acme", "corp:1")
	if err != nil {
		t.Fatal(err)
	}
	if got := store.AccountStateOf(erin, time.Now().UTC()); got.State != store.AccountEnabled {
		t.Fatalf("erin after the refused locks = %+v", got)
	}
	key, err := e.Store().InTenant(store.DefaultTenantID).CreateAPIKey("erin-key", erin.ID)
	if err != nil {
		t.Fatal(err)
	}

	until := time.Now().Add(time.Hour)
	if err := acc.Lock("acme", "corp:1", &until, store.LockReasonSecurity); err != nil {
		t.Fatalf("lock an ordinary account = %v", err)
	}
	c := erinBrowser(t)
	status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme")
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("a locked account's sign-in = %d %q, want the sign-in page", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorAccountLocked || params["reason"] != store.LockReasonSecurity || params["until"] == nil {
		t.Fatalf("the sign-in page shows %q %v, want ACCOUNT_LOCKED with the lock", code, params)
	}
	if signedIn(t, e, c) {
		t.Fatal("a locked account got a session")
	}
	if _, err := e.Store().ResolveAPIKey(key); err != nil {
		t.Fatalf("a locked account's API key = %v, want it to work", err)
	}
	if page, _, err := acc.List("acme", 0, 10); err != nil || len(page) != 2 || page[1].Disabled {
		t.Fatalf("list = %+v %v, want erin listed and not disabled", page, err)
	}

	if err := acc.Unlock("acme", "corp:1"); err != nil {
		t.Fatalf("unlock an ordinary account = %v", err)
	}

	// A lock an administrator wrote is the administrator's: the module can
	// neither lift it nor replace it with its own.
	if _, err := e.Store().InTenant(store.DefaultTenantID).LockUser(erin.ID, store.LockReasonAdmin, nil); err != nil {
		t.Fatal(err)
	}
	isAdminLock := func(err error) bool {
		var pe *messages.ProductError
		return errors.As(err, &pe) && pe.Code() == messages.ErrorStateReasonInvalid && pe.Params()["reason"] == store.LockReasonAdmin
	}
	if err := acc.Unlock("acme", "corp:1"); !isAdminLock(err) {
		t.Fatalf("unlock an administrator's lock = %v", err)
	}
	if err := acc.Lock("acme", "corp:1", &until, store.LockReasonPolicy); !isAdminLock(err) {
		t.Fatalf("relock over an administrator's lock = %v", err)
	}
	if got, err := e.Store().UserByID(erin.ID); err != nil || store.AccountStateOf(got, time.Now().UTC()).Lock.Reason != store.LockReasonAdmin {
		t.Fatalf("erin after the module's attempts = %+v %v", got, err)
	}
	if _, err := e.Store().InTenant(store.DefaultTenantID).UnlockUser(erin.ID); err != nil {
		t.Fatal(err)
	}
	c = erinBrowser(t)
	if status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/" {
		t.Fatalf("sign-in after the unlock = %d %q, want the console", status, location)
	}
	if !signedIn(t, e, c) {
		t.Fatal("no session after the unlock")
	}
}

// erinBrowser is a browser whose sign-ins through the fake connector are
// the person acme knows as corp:1, erin.
func erinBrowser(t *testing.T) *http.Client {
	t.Helper()
	c := browser(t)
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "corp:1")
			q.Set("username", "erin")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return c
}
