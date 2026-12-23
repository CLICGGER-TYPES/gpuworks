package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// lockRow writes a lock straight to the table, as another process sharing
// the database, or a lock written before this one started, leaves it: this
// store's caches are not told.
//
// The store keeps UTC times (utcTime): SQLite holds a datetime as text with
// its offset, and chk_users_locked_until compares that text, so a row written
// with a local-zone time only passes the CHECK in a zone whose offset sorts
// the same way. The helper writes the way the store does.
func lockRow(t *testing.T, st *Store, id uint, at time.Time, until *time.Time, reason string) {
	t.Helper()
	at, until = at.UTC(), utcTime(until)
	if err := st.DB().Exec("UPDATE users SET locked_at = ?, locked_until = ?, lock_reason = ? WHERE id = ?", at, until, reason, id).Error; err != nil {
		t.Fatal(err)
	}
}

// What each state refuses, for each use (ADR 0100 decision 1): a lock
// refuses everything but an API key, a disabled account everything, a
// disabled and locked account is refused as disabled, and a lock whose end
// has passed is no lock.
func TestAccountRefusalIsTheTableOfDecisionOne(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	reason := LockReasonSecurity
	enabled := User{}
	locked := User{LockedAt: &past, LockReason: &reason}
	lockedUntil := User{LockedAt: &past, LockedUntil: &future, LockReason: &reason}
	expired := User{LockedAt: &past, LockedUntil: &now, LockReason: &reason}
	disabled := User{DisabledAt: &past}
	both := User{DisabledAt: &past, LockedAt: &past, LockReason: &reason}
	uses := []AccountUse{AccountUseSignIn, AccountUseManagementSession, AccountUsePlatformToken, AccountUseAPIKey}
	for _, tc := range []struct {
		name  string
		u     User
		want  []error // per use, in uses order
		state AccountState
	}{
		{"enabled", enabled, []error{nil, nil, nil, nil}, AccountEnabled},
		{"locked", locked, []error{ErrAccountLocked, ErrAccountLocked, ErrAccountLocked, nil}, AccountLocked},
		{"locked until later", lockedUntil, []error{ErrAccountLocked, ErrAccountLocked, ErrAccountLocked, nil}, AccountLocked},
		{"lock ended now", expired, []error{nil, nil, nil, nil}, AccountEnabled},
		{"disabled", disabled, []error{ErrUserDisabled, ErrUserDisabled, ErrUserDisabled, ErrUserDisabled}, AccountDisabled},
		{"disabled and locked", both, []error{ErrUserDisabled, ErrUserDisabled, ErrUserDisabled, ErrUserDisabled}, AccountDisabled},
	} {
		for i, use := range uses {
			if got := AccountRefusal(&tc.u, use, now); got != tc.want[i] {
				t.Errorf("%s, use %d: refusal = %v, want %v", tc.name, use, got, tc.want[i])
			}
		}
		view := AccountStateOf(&tc.u, now)
		if view.State != tc.state || view.APIKeysUsable != (tc.want[3] == nil) || view.DisabledSince != tc.u.DisabledAt {
			t.Errorf("%s: view = %+v, want state %s", tc.name, view, tc.state)
		}
		// The lock shows while it is in force, on a disabled account too.
		if wantLock := tc.name == "locked" || tc.name == "locked until later" || tc.name == "disabled and locked"; (view.Lock != nil) != wantLock {
			t.Errorf("%s: lock = %+v, want one: %v", tc.name, view.Lock, wantLock)
		}
	}
	if v := AccountStateOf(&lockedUntil, now); v.Lock.Reason != LockReasonSecurity || !v.Lock.Since.Equal(past) || !v.Lock.Until.Equal(future) {
		t.Fatalf("lock = %+v", v.Lock)
	}
	// The refusal that names the lock carries it and is still the lock.
	err := AccountRefusalWithLock(&lockedUntil, AccountUseSignIn, now)
	var le *AccountLockedError
	if !errors.Is(err, ErrAccountLocked) || !errors.As(err, &le) || le.Lock.Reason != LockReasonSecurity || !le.Lock.Until.Equal(future) {
		t.Fatalf("refusal with the lock = %#v", err)
	}
	if err := AccountRefusalWithLock(&disabled, AccountUseSignIn, now); err != ErrUserDisabled {
		t.Fatalf("disabled refusal with the lock = %v", err)
	}
}

// The decision is read on every management request and every key check:
// it allocates nothing, whether it allows or refuses.
func TestAccountRefusalAllocatesNothing(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	reason := LockReasonAdmin
	enabled, locked := User{}, User{LockedAt: &past, LockReason: &reason}
	if n := testing.AllocsPerRun(100, func() {
		_ = AccountRefusal(&enabled, AccountUseManagementSession, now)
		_ = AccountRefusal(&locked, AccountUseManagementSession, now)
		_ = AccountRefusal(&locked, AccountUseAPIKey, now)
	}); n != 0 {
		t.Fatalf("AccountRefusal allocates %v times per run", n)
	}
}

// A lock in the table refuses every check site that decision 7 names:
// password sign-in (with the lock), an existing session (read as refused),
// a new session, a platform token (with the lock), a sign-in through an
// identity source and its ticket; the API key keeps working. An expired lock
// refuses nothing. None of the refusals is cached.
func TestALockRefusesEveryCheckButTheAPIKey(t *testing.T) {
	st := openUserIdentitiesStore(t)
	u := insertUser(t, st, "lena", "user", false)
	if _, err := st.LinkIdentity(u.ID, "acme", "corp:7"); err != nil {
		t.Fatal(err)
	}
	session, _, err := st.CreateManagementSession(u, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.InTenant(DefaultTenantID).CreateAPIKey("lena-key", u.ID)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := st.InTenant(DefaultTenantID).CreatePlatformToken(u.ID, "lena-token", PlatformTokenWrite, nil)
	if err != nil {
		t.Fatal(err)
	}
	link, err := st.ExternalIdentities(u.ID)
	if err != nil || len(link) != 1 {
		t.Fatalf("links = %v %v", link, err)
	}
	handle := fmt.Sprintf("%064x", 7)
	ticket, err := st.InTenant(DefaultTenantID).IssueSignInTicket(u.ID, link[0].ID, "acme", handle, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	until := now.Add(time.Hour)
	lockRow(t, st, u.ID, now, &until, LockReasonPolicy)
	isLock := func(err error) bool {
		var le *AccountLockedError
		return errors.As(err, &le) && le.Lock.Reason == LockReasonPolicy && le.Lock.Until != nil && le.Lock.Until.Equal(until)
	}
	if _, err := st.AuthenticateUser("lena", "gpuworks-test-password-2026"); !isLock(err) {
		t.Fatalf("locked sign-in = %#v, want the lock", err)
	}
	if _, err := st.AuthenticateUser("lena", "wrong-password-2026"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("locked sign-in with a wrong password = %v, want ErrNotFound", err)
	}
	if _, _, err := st.ManagementSessionByHash(HashToken(session)); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("a session of a locked account = %v, want ErrAccountLocked", err)
	}
	if _, _, err := st.CreateManagementSession(u, time.Hour, 24*time.Hour); !isLock(err) {
		t.Fatalf("a new session of a locked account = %#v, want the lock", err)
	}
	if _, _, err := st.VerifyPlatformToken(token); !isLock(err) || !errors.Is(err, ErrInvalidPlatformToken) || errors.Is(err, ErrUserDisabled) {
		t.Fatalf("a locked owner's platform token = %v, want the lock and ErrInvalidPlatformToken", err)
	}
	if _, err := st.FindUserByIdentity("acme", "corp:7"); !isLock(err) {
		t.Fatalf("a locked account found by its identity = %v, want the lock", err)
	}
	if _, err := st.RedeemSignInTicket(ticket, "acme", handle); !isLock(err) {
		t.Fatalf("a locked account's ticket = %v, want the lock", err)
	}
	if id, err := st.ResolveAPIKey(key); err != nil || id.UserID != u.ID {
		t.Fatalf("a locked owner's API key = %+v %v, want it to work", id, err)
	}

	// The lock ended (written as another process would): every refusal was
	// read from the row, none cached.
	lockRow(t, st, u.ID, now.Add(-2*time.Hour), &now, LockReasonPolicy)
	if _, err := st.AuthenticateUser("lena", "gpuworks-test-password-2026"); err != nil {
		t.Fatalf("sign-in after the lock ended = %v", err)
	}
	if _, _, err := st.ManagementSessionByHash(HashToken(session)); err != nil {
		t.Fatalf("session after the lock ended = %v", err)
	}
	if _, user, err := st.VerifyPlatformToken(token); err != nil || user.ID != u.ID {
		t.Fatalf("token after the lock ended = %+v %v", user, err)
	}
	if _, err := st.FindUserByIdentity("acme", "corp:7"); err != nil {
		t.Fatalf("identity after the lock ended = %v", err)
	}
}

// A connector's account list says disabled for a disabled account, locked
// or not, through the same projection.
func TestAccountsBySourceProjectsTheState(t *testing.T) {
	st := openUserIdentitiesStore(t)
	a := insertUser(t, st, "ann", "user", false)
	b := insertUser(t, st, "bo", "user", false)
	for i, u := range []*User{a, b} {
		if _, err := st.LinkIdentity(u.ID, "acme", fmt.Sprintf("corp:%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	lockRow(t, st, a.ID, now, nil, LockReasonAdmin)
	lockRow(t, st, b.ID, now, nil, LockReasonAdmin)
	if _, err := st.DisableUser(b.ID); err != nil {
		t.Fatal(err)
	}
	page, _, err := st.InTenant(DefaultTenantID).AccountsBySource("acme", 0, 10)
	if err != nil || len(page) != 2 || page[0].Disabled || !page[1].Disabled {
		t.Fatalf("accounts = %+v %v, want ann enabled (locked) and bo disabled", page, err)
	}
}

// The floor counts the local administrators who can sign in: enabled and
// not locked now (ADR 0100 decision 4). With the other one locked, the last
// one cannot be disabled; once that lock has ended, it can. A local
// administrator who cannot sign in is not on the floor, so disabling one
// that is locked is allowed even when it is the only other one.
func TestTheFloorCountsOnlyAdministratorsWhoCanSignIn(t *testing.T) {
	st := openUserIdentitiesStore(t)
	first, err := st.AuthenticateUser("admin", "gpuworks-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	second := insertUser(t, st, "admin2", "admin", true)
	now := time.Now().UTC()
	until := now.Add(time.Hour)
	lockRow(t, st, second.ID, now, &until, LockReasonAdmin)
	if _, err := st.DisableUser(first.ID); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("disable the only local admin who can sign in = %v, want ErrLastLocalAdmin", err)
	}
	// A locked local administrator is off the floor: disabling it changes
	// nothing the floor counts.
	if _, err := st.DisableUser(second.ID); err != nil {
		t.Fatalf("disable a locked local admin = %v", err)
	}
	if _, err := st.EnableUser(second.ID); err != nil {
		t.Fatal(err)
	}
	// The lock ended: the second one can sign in again, so the first may go.
	lockRow(t, st, second.ID, now.Add(-2*time.Hour), &now, LockReasonAdmin)
	if _, err := st.DisableUser(first.ID); err != nil {
		t.Fatalf("disable with another local admin whose lock ended = %v", err)
	}
	if _, err := st.DisableUser(second.ID); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("disable the remaining local admin = %v, want ErrLastLocalAdmin", err)
	}
}
