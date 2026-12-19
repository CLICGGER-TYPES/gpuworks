package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const tenantTwoPassword = "tenant-two-password-2026"

// tenantCredentials is an account of tenant 2 with every credential it can
// hold: a session, a platform token, an API key (already resolved once, so
// cached), a link to an identity source and an unredeemed sign-in ticket.
type tenantCredentials struct {
	st      *Store
	tenant  *TenantStore
	user    *User
	session string
	token   string
	key     string
	ticket  string
	handle  string
}

func newTenantCredentials(t *testing.T) *tenantCredentials {
	t.Helper()
	st := openUserIdentitiesStore(t)
	tenant := secondTenant(t, st)
	u, err := tenant.CreateLocalUser("tess", "", tenantTwoPassword)
	if err != nil {
		t.Fatal(err)
	}
	link, err := tenant.LinkIdentity(u.ID, "acme", "corp:2")
	if err != nil {
		t.Fatal(err)
	}
	session, _, err := st.CreateManagementSession(u, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := tenant.CreatePlatformToken(u.ID, "tess-token", PlatformTokenWrite, nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := tenant.CreateAPIKey("tess-key", u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveAPIKey(key); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.VerifyPlatformToken(token); err != nil {
		t.Fatal(err)
	}
	handle := fmt.Sprintf("%064x", 2)
	ticket, err := tenant.IssueSignInTicket(u.ID, link.ID, "acme", handle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return &tenantCredentials{st: st, tenant: tenant, user: u, session: session, token: token, key: key, ticket: ticket, handle: handle}
}

// A disabled tenant refuses every credential of its accounts with
// ErrTenantDisabled (ADR 0100 decisions 5 and 7): a password sign-in once
// the password is right (a wrong one is still just wrong), a new session,
// a sign-in through an identity source and its ticket, a platform token and
// an API key, the cached key included. Its sessions were deleted with the
// disable, so they read as gone. Enabling it gives every one back but the
// deleted session and the spent ticket, and the account's own row was never
// written.
func TestADisabledTenantRefusesEveryCredentialOfItsAccounts(t *testing.T) {
	c := newTenantCredentials(t)
	st, tenant, u := c.st, c.tenant, c.user
	before, err := tenant.UserByID(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := st.DisableTenant(context.Background(), 2, LockReasonSecurity)
	if err != nil || disabled.Disabled == nil || disabled.Disabled.Reason != LockReasonSecurity || disabled.Disabled.Since.IsZero() {
		t.Fatalf("disable = %+v, %v", disabled, err)
	}

	if _, err := tenant.AuthenticateUser("tess", tenantTwoPassword); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("sign-in = %v, want ErrTenantDisabled", err)
	}
	if _, err := tenant.AuthenticateUser("tess", "wrong-password-2026"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sign-in with a wrong password = %v, want ErrNotFound", err)
	}
	if _, _, err := st.ManagementSessionByHash(HashToken(c.session)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the session = %v, want it deleted", err)
	}
	if _, _, err := st.CreateManagementSession(u, time.Hour, 24*time.Hour); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("a new session = %v, want ErrTenantDisabled", err)
	}
	if _, err := tenant.FindUserByIdentity("acme", "corp:2"); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("found by identity = %v, want ErrTenantDisabled", err)
	}
	if _, err := st.RedeemSignInTicket(c.ticket, "acme", c.handle); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("ticket = %v, want ErrTenantDisabled", err)
	}
	_, _, err = st.VerifyPlatformToken(c.token)
	if !errors.Is(err, ErrTenantDisabled) || !errors.Is(err, ErrInvalidPlatformToken) || errors.Is(err, ErrUserDisabled) {
		t.Fatalf("platform token = %v, want ErrTenantDisabled and ErrInvalidPlatformToken", err)
	}
	_, err = st.ResolveAPIKey(c.key)
	if !errors.Is(err, ErrTenantDisabled) || !errors.Is(err, ErrInvalidAPIKey) || APIKeyCheckOutcome(err) != CheckRefused {
		t.Fatalf("API key = %v, want a refused ErrTenantDisabled", err)
	}
	if pe, ok := AccountRefusalError(err); !ok || pe.Code() != messages.ErrorTenantDisabled {
		t.Fatalf("the refusal's code = %v %v, want %s", pe, ok, messages.ErrorTenantDisabled)
	}

	if _, err := st.EnableTenant(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := tenant.AuthenticateUser("tess", tenantTwoPassword); err != nil {
		t.Fatalf("sign-in after the enable = %v", err)
	}
	if _, _, err := st.CreateManagementSession(u, time.Hour, 24*time.Hour); err != nil {
		t.Fatalf("a session after the enable = %v", err)
	}
	if _, _, err := st.VerifyPlatformToken(c.token); err != nil {
		t.Fatalf("platform token after the enable = %v", err)
	}
	if id, err := st.ResolveAPIKey(c.key); err != nil || id.UserID != u.ID {
		t.Fatalf("API key after the enable = %+v %v", id, err)
	}
	if _, err := tenant.FindUserByIdentity("acme", "corp:2"); err != nil {
		t.Fatalf("identity after the enable = %v", err)
	}
	after, err := tenant.UserByID(u.ID)
	if err != nil || fmt.Sprint(*after) != fmt.Sprint(*before) {
		t.Fatalf("the account row changed:\nbefore %+v\nafter  %+v (%v)", before, after, err)
	}
}

// The tenant's refusal comes before the account's: a disabled account of a
// disabled tenant is told TENANT_DISABLED, the layer nobody in the tenant
// can undo; once the tenant is enabled, the account is exactly as it was,
// disabled or locked.
func TestTheTenantIsRefusedBeforeItsAccount(t *testing.T) {
	c := newTenantCredentials(t)
	st, tenant := c.st, c.tenant
	locked, err := tenant.CreateLocalUser("lou", "", tenantTwoPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tenant.DisableUser(c.user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tenant.LockUser(locked.ID, LockReasonPolicy, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 2, LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tess", "lou"} {
		if _, err := tenant.AuthenticateUser(name, tenantTwoPassword); !errors.Is(err, ErrTenantDisabled) {
			t.Fatalf("%s's sign-in = %v, want ErrTenantDisabled first", name, err)
		}
	}
	if _, err := st.EnableTenant(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := tenant.AuthenticateUser("tess", tenantTwoPassword); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("the disabled account after the enable = %v, want ErrUserDisabled", err)
	}
	if _, err := tenant.AuthenticateUser("lou", tenantTwoPassword); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("the locked account after the enable = %v, want ErrAccountLocked", err)
	}
}

// Disabling refuses the default tenant, a reason outside the closed set and
// a tenant that does not exist; a second disable or enable writes nothing
// and announces nothing. Disabling deletes the tenant's sessions only, and
// announces each, then the tenant's new state, after the commit; enabling
// announces its state.
func TestDisableAndEnableTenantWriteOnceAndAnnounce(t *testing.T) {
	c := newTenantCredentials(t)
	st := c.st
	ctx := context.Background()
	admin, err := st.AuthenticateUser("admin", "gpuworks-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	adminSession, _, err := st.CreateManagementSession(admin, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(ctx, DefaultTenantID, LockReasonAdmin); !errors.Is(err, ErrTenantDefaultProtected) {
		t.Fatalf("disable the default tenant = %v, want ErrTenantDefaultProtected", err)
	}
	if _, err := st.DisableTenant(ctx, 2, "billing"); !errors.Is(err, ErrStateReasonInvalid) {
		t.Fatalf("disable for billing = %v, want ErrStateReasonInvalid", err)
	}
	if _, err := st.DisableTenant(ctx, 9, LockReasonAdmin); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("disable tenant 9 = %v, want ErrTenantNotFound", err)
	}
	if _, err := st.EnableTenant(ctx, 9); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("enable tenant 9 = %v, want ErrTenantNotFound", err)
	}

	sub := st.Bus.Subscribe(16, TenantStateTopic, "management-session")
	defer sub.Close()
	first, err := st.DisableTenant(ctx, 2, LockReasonAdmin)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	disableTimer := time.NewTimer(2 * time.Second)
	defer disableTimer.Stop()
	for len(got) < 2 {
		select {
		case ev := <-sub.C():
			got = append(got, ev.Topic+"|"+ev.Key+"|"+ev.Reason)
		case <-disableTimer.C:
			t.Fatalf("disable tenant published %d/2 events (%v) before timeout", len(got), got)
		}
	}
	if want := []string{"management-session|" + HashToken(c.session) + "|tenant-disabled", TenantStateTopic + "|2|disabled"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if change, ok := TenantStateChangeOf(bus.Event{Topic: TenantStateTopic, Key: "2", Reason: "disabled"}); !ok || change.Tenant != 2 || change.State != TenantStateDisabled {
		t.Fatalf("TenantStateChangeOf = %+v %v", change, ok)
	}
	for _, bad := range []bus.Event{{Topic: AccountStateTopic, Key: "2", Reason: "disabled"}, {Topic: TenantStateTopic, Key: "0", Reason: "disabled"}, {Topic: TenantStateTopic, Key: "x", Reason: "disabled"}, {Topic: TenantStateTopic, Key: "2", Reason: "locked"}} {
		if _, ok := TenantStateChangeOf(bad); ok {
			t.Fatalf("TenantStateChangeOf(%+v) read it", bad)
		}
	}
	if _, _, err := st.ManagementSessionByHash(HashToken(adminSession)); err != nil {
		t.Fatalf("the default tenant's session = %v, want it kept", err)
	}

	again, err := st.DisableTenant(ctx, 2, LockReasonPolicy)
	if err != nil || again.Disabled == nil || again.Disabled.Reason != LockReasonAdmin || !again.Disabled.Since.Equal(first.Disabled.Since) {
		t.Fatalf("a second disable = %+v, %v; want the first one kept", again, err)
	}
	if _, err := st.EnableTenant(ctx, 2); err != nil {
		t.Fatal(err)
	}
	enableTimer := time.NewTimer(2 * time.Second)
	defer enableTimer.Stop()
	var enableEvent bus.Event
	select {
	case enableEvent = <-sub.C():
	case <-enableTimer.C:
		t.Fatal("enable tenant did not publish an event before timeout")
	}
	if enableEvent.Topic != TenantStateTopic || enableEvent.Key != "2" || enableEvent.Reason != string(TenantStateEnabled) {
		t.Fatalf("enable event = %+v (a second disable must announce nothing)", enableEvent)
	}
	if again, err := st.EnableTenant(ctx, 2); err != nil || again.Disabled != nil {
		t.Fatalf("a second enable = %+v, %v", again, err)
	}
	select {
	case ev := <-sub.C():
		t.Fatalf("a second enable announced %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
	read, err := st.TenantByID(ctx, 2)
	if err != nil || read.Disabled != nil {
		t.Fatalf("tenant 2 = %+v, %v; want enabled", read, err)
	}
}

// A tenant's state is read from the snapshot by the checks on every
// request (the platform token and the API key), and from its row by the
// ones that start a sign-in. A disable written by another process (straight
// to the table here) refuses a sign-in at once, and the request checks
// from this process's next read of the states, which the server makes
// every minute (ADR 0100 decision 7).
func TestAnotherProcesssDisableReachesTheSnapshotOnItsNextRead(t *testing.T) {
	c := newTenantCredentials(t)
	st, tenant := c.st, c.tenant
	if err := st.DB().Exec(`UPDATE tenants SET disabled_at = ?, disable_reason = ? WHERE id = 2`, time.Now().UTC(), LockReasonAdmin).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := tenant.AuthenticateUser("tess", tenantTwoPassword); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("sign-in = %v, want the row read at once", err)
	}
	if _, err := st.ResolveAPIKey(c.key); err != nil {
		t.Fatalf("API key before the next read = %v, want the snapshot's answer", err)
	}
	if err := st.LoadTenantStates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveAPIKey(c.key); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("API key after the next read = %v, want ErrTenantDisabled", err)
	}
	if _, _, err := st.VerifyPlatformToken(c.token); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("platform token after the next read = %v, want ErrTenantDisabled", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); st.RefreshTenantStates(ctx, 10*time.Millisecond, nil) }()
	if err := st.DB().Exec(`UPDATE tenants SET disabled_at = NULL, disable_reason = NULL WHERE id = 2`).Error; err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for st.TenantRefusal(2) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the refresh never read the enable")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

// A tenant missing from the snapshot reads as enabled: every tenant is
// created enabled and only DisableTenant puts one in, so a tenant created
// after the snapshot was built is rightly enabled. The default tenant is
// never refused and never reads the snapshot.
func TestATenantMissingFromTheSnapshotIsEnabled(t *testing.T) {
	st := openUserIdentitiesStore(t)
	if err := st.LoadTenantStates(context.Background()); err != nil {
		t.Fatal(err)
	}
	created, err := st.CreateTenant(context.Background(), NewTenant{Slug: "late", Name: "Late"}, func() *TenantLimit { return &TenantLimit{Max: 10} })
	if err != nil {
		t.Fatal(err)
	}
	if created.Tenant.Disabled != nil {
		t.Fatalf("a new tenant = %+v, want it enabled", created.Tenant)
	}
	if err := st.TenantRefusal(created.Tenant.ID); err != nil {
		t.Fatalf("a tenant created after the snapshot = %v, want enabled", err)
	}
	if err := st.TenantRefusal(DefaultTenantID); err != nil {
		t.Fatal(err)
	}
}

// The check on every request allocates nothing, allowing or refusing.
func TestTenantRefusalAllocatesNothing(t *testing.T) {
	st := openUserIdentitiesStore(t)
	secondTenant(t, st)
	if err := st.DB().Create(&Tenant{ID: 3, Slug: "third", Name: "Third"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 3, LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() {
		_ = st.TenantRefusal(DefaultTenantID)
		_ = st.TenantRefusal(2)
		_ = st.TenantRefusal(3)
	}); n != 0 {
		t.Fatalf("TenantRefusal allocates %v times per run", n)
	}
}

// A snapshot that cannot be built refuses with the read's error, never as
// enabled, and the default tenant is still answered: a key of another
// tenant is then a key the store could not check (503), not a valid one.
func TestTenantStatesThatCannotBeReadFailClosed(t *testing.T) {
	c := newTenantCredentials(t)
	st := c.st
	st.tenantStates.disabled.Store(nil)
	if err := st.DB().Exec(`ALTER TABLE tenants RENAME TO tenants_away`).Error; err != nil {
		t.Fatal(err)
	}
	err := st.TenantRefusal(2)
	if err == nil || errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("an unread state = %v, want the read's error", err)
	}
	if err := st.TenantRefusal(DefaultTenantID); err != nil {
		t.Fatalf("the default tenant = %v", err)
	}
	if _, err := st.ResolveAPIKey(c.key); err == nil || APIKeyCheckOutcome(err) != CheckUnchecked {
		t.Fatalf("API key = %v, want unchecked", err)
	}
	if _, _, err := st.VerifyPlatformToken(c.token); err == nil || errors.Is(err, ErrInvalidPlatformToken) {
		t.Fatalf("platform token = %v, want a read error, not a refusal", err)
	}
	if err := st.DB().Exec(`ALTER TABLE tenants_away RENAME TO tenants`).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.TenantRefusal(2); err != nil {
		t.Fatalf("once the table reads again = %v", err)
	}
}

// A rebuild that fails after a disable holds the disabled tenant in the
// snapshot this process has, so the disable refuses here until the next
// read; a snapshot never built stays unbuilt, so the next check reads the
// table and every other disabled tenant is still refused.
func TestAFailedRebuildAfterADisableHoldsItOnlyInABuiltSnapshot(t *testing.T) {
	st := openUserIdentitiesStore(t)
	st.tenantStates.disabled.Store(nil)
	st.holdDisabled(3)
	if st.tenantStates.disabled.Load() != nil {
		t.Fatal("an unbuilt snapshot was replaced by one holding tenant 3 alone")
	}
	built := map[TenantID]struct{}{2: {}}
	st.tenantStates.disabled.Store(&built)
	st.holdDisabled(3)
	for _, id := range []TenantID{2, 3} {
		if err := st.TenantRefusal(id); !errors.Is(err, ErrTenantDisabled) {
			t.Fatalf("tenant %d = %v, want ErrTenantDisabled", id, err)
		}
	}
	if len(built) != 1 {
		t.Fatalf("the snapshot was changed in place: %v", built)
	}
}
