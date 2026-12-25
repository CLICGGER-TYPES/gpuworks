package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/mfa"
)

func openMFAStore(t *testing.T) *Store {
	t.Helper()
	st := openUserIdentitiesStore(t)
	box, err := auth.NewSecretbox("mfa-test-master")
	if err != nil {
		t.Fatal(err)
	}
	st.SetSecretbox(box)
	return st
}

func totpCodeAt(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	code, err := mfa.TOTPCode(secret, mfa.TOTPStep(now))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// enableTOTP adds a TOTP factor to id at now and returns its secret.
func enableTOTP(t *testing.T, st *Store, id uint, now time.Time) string {
	t.Helper()
	tenant := st.InTenant(DefaultTenantID)
	e, err := tenant.BeginTOTPEnrollment(id, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tenant.EnableTOTP(id, e.Token, totpCodeAt(t, e.Secret, now), now); err != nil {
		t.Fatal(err)
	}
	return e.Secret
}

func methodsOf(t *testing.T, st *Store, id uint) string {
	t.Helper()
	ms, err := st.InTenant(DefaultTenantID).MFAMethods(id)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(ms)
}

// Every method the server lists has its verification and deletion in the
// store, so adding a method to mfa.Methods without them fails here.
func TestEveryMFAMethodHasAStore(t *testing.T) {
	for _, m := range mfa.Methods() {
		ms, ok := mfaMethodStores[m]
		if !ok || ms.verify == nil || ms.deleteMaterial == nil {
			t.Errorf("method %q has no store entry", m)
		}
	}
	for m := range mfaMethodStores {
		if !mfa.Known(m) {
			t.Errorf("store entry for %q, which mfa.Methods does not list", m)
		}
	}
}

// An enrollment stores nothing until it is finished with a code of its
// secret; the secret is stored sealed, and the token works only for its
// account, before it expires.
//
//	go test -tags tenantguard ./internal/server/store -run 'MFA|TOTP'
func TestTOTPEnrollmentStoresTheSealedSecretOnlyWithACode(t *testing.T) {
	st := openMFAStore(t)
	tenant := st.InTenant(DefaultTenantID)
	bob := insertUser(t, st, "bob", "user", false)
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)

	e, err := tenant.BeginTOTPEnrollment(bob.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := methodsOf(t, st, bob.ID); got != "[]" {
		t.Fatalf("a started enrollment added %s", got)
	}
	for name, tc := range map[string]struct {
		id    uint
		token string
		code  string
		at    time.Time
		want  error
	}{
		"another account":   {1, e.Token, totpCodeAt(t, e.Secret, now), now, ErrMFAEnrollmentInvalid},
		"forged token":      {bob.ID, e.Token[:len(e.Token)-4] + "AAAA", totpCodeAt(t, e.Secret, now), now, ErrMFAEnrollmentInvalid},
		"not a token":       {bob.ID, "!!", totpCodeAt(t, e.Secret, now), now, ErrMFAEnrollmentInvalid},
		"expired":           {bob.ID, e.Token, totpCodeAt(t, e.Secret, now.Add(MFAEnrollmentTTL)), now.Add(MFAEnrollmentTTL), ErrMFAEnrollmentInvalid},
		"wrong code":        {bob.ID, e.Token, "000000", now, ErrMFACodeInvalid},
		"code of long ago":  {bob.ID, e.Token, totpCodeAt(t, e.Secret, now.Add(-2*time.Minute)), now, ErrMFACodeInvalid},
		"not a code at all": {bob.ID, e.Token, "", now, ErrMFACodeInvalid},
	} {
		if err := tenant.EnableTOTP(tc.id, tc.token, tc.code, tc.at); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	// Another tenant's handle refuses a token of this tenant.
	if err := st.InTenant(TenantID(2)).EnableTOTP(bob.ID, e.Token, totpCodeAt(t, e.Secret, now), now); !errors.Is(err, ErrMFAEnrollmentInvalid) {
		t.Fatalf("another tenant's enable = %v", err)
	}
	if got := methodsOf(t, st, bob.ID); got != "[]" {
		t.Fatalf("a refused enrollment added %s", got)
	}

	if err := tenant.EnableTOTP(bob.ID, e.Token, totpCodeAt(t, e.Secret, now), now); err != nil {
		t.Fatal(err)
	}
	if got := methodsOf(t, st, bob.ID); got != "[totp]" {
		t.Fatalf("methods after enable = %s", got)
	}
	var stored TOTPFactor
	if err := st.DB().Raw(`SELECT * FROM mfa_totp_factors`).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Secret == "" || strings.Contains(stored.Secret, e.Secret) || stored.LastStep != mfa.TOTPStep(now) || stored.TenantID != DefaultTenantID {
		t.Fatalf("stored %+v: want the secret sealed and the code's step used", stored)
	}
	// The same token again, or a new enrollment, finds the factor there.
	if err := tenant.EnableTOTP(bob.ID, e.Token, totpCodeAt(t, e.Secret, now.Add(30*time.Second)), now.Add(30*time.Second)); !errors.Is(err, ErrMFAAlreadyEnrolled) {
		t.Fatalf("a second enable = %v", err)
	}
	if _, err := tenant.BeginTOTPEnrollment(bob.ID, now); !errors.Is(err, ErrMFAAlreadyEnrolled) {
		t.Fatalf("an enrollment with one there = %v", err)
	}
	if _, err := st.InTenant(TenantID(2)).BeginTOTPEnrollment(bob.ID, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant's enrollment = %v, want ErrNotFound", err)
	}
}

// Without a secretbox nothing can be added or checked.
func TestMFANeedsTheSecretbox(t *testing.T) {
	st := openMFAStore(t)
	tenant := st.InTenant(DefaultTenantID)
	now := time.Now().UTC()
	secret := enableTOTP(t, st, 1, now)
	st.SetSecretbox(nil)
	if _, err := tenant.BeginTOTPEnrollment(1, now); !errors.Is(err, ErrMFAUnavailable) {
		t.Fatalf("enrollment = %v", err)
	}
	if err := tenant.EnableTOTP(1, "x", "123456", now); !errors.Is(err, ErrMFAUnavailable) {
		t.Fatalf("enable = %v", err)
	}
	if err := tenant.VerifyMFA(1, mfa.MethodTOTP, totpCodeAt(t, secret, now.Add(time.Minute)), now.Add(time.Minute)); !errors.Is(err, ErrMFAUnavailable) {
		t.Fatalf("verify = %v", err)
	}
}

// A code is accepted once: the same code again or an older one is refused,
// and the factor's last use is recorded.
func TestVerifyMFAAcceptsEachCodeOnce(t *testing.T) {
	st := openMFAStore(t)
	tenant := st.InTenant(DefaultTenantID)
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	secret := enableTOTP(t, st, 1, now)
	later := now.Add(time.Minute)

	if err := tenant.VerifyMFA(1, mfa.MethodTOTP, totpCodeAt(t, secret, now), later); !errors.Is(err, ErrMFACodeInvalid) {
		t.Fatalf("the code used to enable = %v", err)
	}
	if err := tenant.VerifyMFA(1, mfa.MethodTOTP, "000000", later); !errors.Is(err, ErrMFACodeInvalid) {
		t.Fatalf("a wrong code = %v", err)
	}
	code := totpCodeAt(t, secret, later)
	if err := tenant.VerifyMFA(1, mfa.MethodTOTP, code, later); err != nil {
		t.Fatalf("the current code = %v", err)
	}
	var f MFAFactor
	if err := st.DB().First(&f).Error; err != nil || f.LastUsedAt == nil || !f.LastUsedAt.Equal(later) {
		t.Fatalf("factor after a sign-in = %+v, %v; want last used %v", f, err, later)
	}
	if err := tenant.VerifyMFA(1, mfa.MethodTOTP, code, later); !errors.Is(err, ErrMFACodeInvalid) {
		t.Fatalf("the same code again = %v", err)
	}
	next := later.Add(30 * time.Second)
	if err := tenant.VerifyMFA(1, mfa.MethodTOTP, totpCodeAt(t, secret, next), next); err != nil {
		t.Fatalf("the next code = %v", err)
	}
	bob := insertUser(t, st, "bob", "user", false)
	if err := tenant.VerifyMFA(bob.ID, mfa.MethodTOTP, "123456", later); !errors.Is(err, ErrMFANotEnrolled) {
		t.Fatalf("an account without one = %v", err)
	}
	if err := tenant.VerifyMFA(1, "sms", "123456", later); !errors.Is(err, ErrMFAMethodUnknown) {
		t.Fatalf("an unknown method = %v", err)
	}
	if err := st.InTenant(TenantID(2)).VerifyMFA(1, mfa.MethodTOTP, totpCodeAt(t, secret, next.Add(30*time.Second)), next.Add(30*time.Second)); !errors.Is(err, ErrMFANotEnrolled) {
		t.Fatalf("another tenant's handle = %v, want ErrMFANotEnrolled", err)
	}
}

// The account removes its own factor with a current code, and with it what
// the method kept.
func TestRemoveMFANeedsACurrentCode(t *testing.T) {
	st := openMFAStore(t)
	tenant := st.InTenant(DefaultTenantID)
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	secret := enableTOTP(t, st, 1, now)
	later := now.Add(time.Minute)
	if err := tenant.RemoveMFA(1, mfa.MethodTOTP, "000000", later); !errors.Is(err, ErrMFACodeInvalid) {
		t.Fatalf("a wrong code = %v", err)
	}
	if got := methodsOf(t, st, 1); got != "[totp]" {
		t.Fatalf("a refused removal left %s", got)
	}
	if err := tenant.RemoveMFA(1, mfa.MethodTOTP, totpCodeAt(t, secret, later), later); err != nil {
		t.Fatal(err)
	}
	assertNoMFARows(t, st)
	if err := tenant.RemoveMFA(1, mfa.MethodTOTP, totpCodeAt(t, secret, later), later); !errors.Is(err, ErrMFANotEnrolled) {
		t.Fatalf("removing again = %v", err)
	}
}

func assertNoMFARows(t *testing.T, st *Store) {
	t.Helper()
	for _, table := range []string{"mfa_factors", "mfa_totp_factors"} {
		var n int64
		if err := st.DB().Table(table).Count(&n).Error; err != nil || n != 0 {
			t.Fatalf("%s rows = %d, %v; want none", table, n, err)
		}
	}
}

// An administrator resets another account's factors and its sessions end;
// their own and a local administrator's are refused, and an account without
// one is answered as it is.
func TestResetUserMFA(t *testing.T) {
	st := openMFAStore(t)
	tenant := st.InTenant(DefaultTenantID)
	now := time.Now().UTC()
	bob := insertUser(t, st, "bob", "user", false)
	enableTOTP(t, st, bob.ID, now)
	if _, _, err := st.CreateManagementSession(bob, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := tenant.ResetUserMFA(1, 1); !errors.Is(err, ErrOwnMFAReset) {
		t.Fatalf("own = %v", err)
	}
	if _, err := tenant.ResetUserMFA(bob.ID, 1); !errors.Is(err, ErrLocalAdminMFAReset) {
		t.Fatalf("a local administrator's = %v", err)
	}
	if _, err := tenant.ResetUserMFA(1, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing account = %v", err)
	}
	if _, err := st.InTenant(TenantID(2)).ResetUserMFA(1, bob.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant's = %v", err)
	}
	if _, err := tenant.ResetUserMFA(1, bob.ID); err != nil {
		t.Fatal(err)
	}
	assertNoMFARows(t, st)
	var sessions int64
	if err := st.DB().Model(&ManagementSession{}).Where("user_id = ?", bob.ID).Count(&sessions).Error; err != nil || sessions != 0 {
		t.Fatalf("sessions after the reset = %d, %v", sessions, err)
	}
	if _, err := tenant.ResetUserMFA(1, bob.ID); err != nil {
		t.Fatalf("resetting again = %v", err)
	}
}

// The offline reset-password removes the factors with the password; an
// ordinary password change keeps them.
func TestRecoverUserPasswordRemovesTheSecondFactors(t *testing.T) {
	st := openMFAStore(t)
	enableTOTP(t, st, 1, time.Now().UTC())
	if err := st.SetUserPassword("admin", "gpuworks-test-password-2027"); err != nil {
		t.Fatal(err)
	}
	if got := methodsOf(t, st, 1); got != "[totp]" {
		t.Fatalf("a password change left %s", got)
	}
	if err := st.RecoverUserPassword("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	assertNoMFARows(t, st)
}

// The methods of a page of accounts come in one read.
func TestMFAMethodsOfUsers(t *testing.T) {
	st := openMFAStore(t)
	bob := insertUser(t, st, "bob", "user", false)
	enableTOTP(t, st, bob.ID, time.Now().UTC())
	got, err := st.InTenant(DefaultTenantID).MFAMethodsOfUsers([]uint{1, bob.ID})
	if err != nil || fmt.Sprint(got) != fmt.Sprintf("map[%d:[totp]]", bob.ID) {
		t.Fatalf("methods = %v, %v", got, err)
	}
	if got, err := st.InTenant(DefaultTenantID).MFAMethodsOfUsers(nil); err != nil || len(got) != 0 {
		t.Fatalf("no accounts = %v, %v", got, err)
	}
}

// A password sign-in of an account with factors gets a ticket, which
// finishes the sign-in once with a current code; wrong codes count against
// it until it is gone, and it expires. An account without factors gets none.
func TestMFAChallengeFinishesASignInOnce(t *testing.T) {
	st := openMFAStore(t)
	tenant := st.InTenant(DefaultTenantID)
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	admin, err := tenant.UserByID(1)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _, methods, err := tenant.BeginMFAChallenge(admin, now); err != nil || raw != "" || len(methods) != 0 {
		t.Fatalf("without factors = %q %v %v, want no second step", raw, methods, err)
	}
	secret := enableTOTP(t, st, 1, now.Add(-time.Minute))

	raw, expires, methods, err := tenant.BeginMFAChallenge(admin, now)
	if err != nil || raw == "" || !expires.Equal(now.Add(MFAChallengeTTL)) || fmt.Sprint(methods) != "[totp]" {
		t.Fatalf("begin = %q %v %v %v", raw, expires, methods, err)
	}
	var stored MFAChallenge
	if err := st.DB().First(&stored).Error; err != nil || stored.TokenHash != HashToken(raw) || stored.TokenHash == raw {
		t.Fatalf("stored %+v, %v: want only the ticket's hash", stored, err)
	}
	if u, err := tenant.MFAChallengeAccount(raw, now); err != nil || u.ID != 1 {
		t.Fatalf("account = %+v, %v", u, err)
	}
	for _, bad := range []string{"", "not-a-ticket"} {
		if _, _, err := tenant.CompleteMFAChallenge(bad, mfa.MethodTOTP, totpCodeAt(t, secret, now), now); !errors.Is(err, ErrMFAChallengeInvalid) {
			t.Fatalf("ticket %q = %v", bad, err)
		}
	}
	if _, _, err := st.InTenant(TenantID(2)).CompleteMFAChallenge(raw, mfa.MethodTOTP, totpCodeAt(t, secret, now), now); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("another tenant's = %v", err)
	}
	if _, _, err := tenant.CompleteMFAChallenge(raw, mfa.MethodTOTP, "000000", now); !errors.Is(err, ErrMFACodeInvalid) {
		t.Fatalf("a wrong code = %v", err)
	}
	if err := st.DB().First(&stored).Error; err != nil || stored.Attempts != 1 {
		t.Fatalf("attempts after a wrong code = %+v, %v", stored, err)
	}
	u, method, err := tenant.CompleteMFAChallenge(raw, "", totpCodeAt(t, secret, now), now)
	if err != nil || u.ID != 1 || method != mfa.MethodTOTP {
		t.Fatalf("complete = %+v %q %v", u, method, err)
	}
	if _, _, err := tenant.CompleteMFAChallenge(raw, mfa.MethodTOTP, totpCodeAt(t, secret, now.Add(30*time.Second)), now.Add(30*time.Second)); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("the ticket again = %v", err)
	}

	// Wrong codes up to the limit delete the ticket.
	raw, _, _, err = tenant.BeginMFAChallenge(admin, now)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < MFAChallengeAttempts; i++ {
		if _, _, err := tenant.CompleteMFAChallenge(raw, mfa.MethodTOTP, "000000", now); !errors.Is(err, ErrMFACodeInvalid) {
			t.Fatalf("wrong code %d = %v", i, err)
		}
	}
	later := now.Add(30 * time.Second)
	if _, _, err := tenant.CompleteMFAChallenge(raw, mfa.MethodTOTP, totpCodeAt(t, secret, later), later); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("after %d wrong codes = %v", MFAChallengeAttempts, err)
	}

	// An expired ticket is refused, and swept by the next sign-in.
	raw, _, _, err = tenant.BeginMFAChallenge(admin, now)
	if err != nil {
		t.Fatal(err)
	}
	expired := now.Add(MFAChallengeTTL)
	if _, err := tenant.MFAChallengeAccount(raw, expired); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("expired account read = %v", err)
	}
	if _, _, err := tenant.CompleteMFAChallenge(raw, mfa.MethodTOTP, totpCodeAt(t, secret, expired), expired); !errors.Is(err, ErrMFAChallengeInvalid) {
		t.Fatalf("expired = %v", err)
	}
	if _, _, _, err := tenant.BeginMFAChallenge(admin, expired); err != nil {
		t.Fatal(err)
	}
	var left int64
	if err := st.DB().Model(&MFAChallenge{}).Count(&left).Error; err != nil || left != 1 {
		t.Fatalf("challenges after the sweep = %d, %v; want the new one only", left, err)
	}
}

// A new password ends the account's pending second steps, whether its owner
// changed it or an administrator reset it: a ticket stands for the old
// password, so a right code with it opens no session any more. Another
// account's ticket is left as it was.
//
//	go test ./internal/server/store -run 'TestAPasswordChangeEndsThePendingSecondSteps'
func TestAPasswordChangeEndsThePendingSecondSteps(t *testing.T) {
	st := openMFAStore(t)
	tenant := st.InTenant(DefaultTenantID)
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	bob := insertUser(t, st, "bob", "user", false)
	carol := insertUser(t, st, "carol", "user", false)
	bobSecret := enableTOTP(t, st, bob.ID, now.Add(-time.Minute))
	carolSecret := enableTOTP(t, st, carol.ID, now.Add(-time.Minute))
	begin := func(u *User) string {
		t.Helper()
		fresh, err := tenant.UserByID(u.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, _, _, err := tenant.BeginMFAChallenge(fresh, now)
		if err != nil || raw == "" {
			t.Fatalf("begin for %s = %q, %v", u.Username, raw, err)
		}
		return raw
	}
	carolTicket := begin(carol)

	for name, change := range map[string]func() error{
		"changed by its owner": func() error { return tenant.SetUserPassword("bob", "gpuworks-test-password-2027") },
		"reset by an administrator": func() error {
			_, err := tenant.ResetUserPassword(1, bob.ID, "gpuworks-test-password-2028")
			return err
		},
	} {
		ticket := begin(bob)
		if err := change(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, _, err := tenant.CompleteMFAChallenge(ticket, mfa.MethodTOTP, totpCodeAt(t, bobSecret, now), now); !errors.Is(err, ErrMFAChallengeInvalid) {
			t.Fatalf("%s: the old ticket with a right code = %v, want ErrMFAChallengeInvalid", name, err)
		}
	}
	if u, _, err := tenant.CompleteMFAChallenge(carolTicket, mfa.MethodTOTP, totpCodeAt(t, carolSecret, now), now); err != nil || u.ID != carol.ID {
		t.Fatalf("another account's ticket = %+v, %v", u, err)
	}
}
