package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// pinLock pins every lock's start, so wire JSON can be compared byte for
// byte; the end is the one the test chose. It writes the column straight.
func pinLock(t *testing.T, rig *tokenRig) {
	t.Helper()
	fixAccountTimes(t, rig)
	if err := rig.st.DB().Exec(`UPDATE users SET locked_at = ? WHERE locked_at IS NOT NULL`, "2026-11-05 12:00:00").Error; err != nil {
		t.Fatal(err)
	}
}

// The lock routes are an administrator's, from a login session (users.manage):
// a member is refused with ADMINISTRATOR_REQUIRED, an anonymous caller with
// 401, and a platform token as on every account route.
func TestLockRoutesRequireAnAdministratorSession(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	user, member := disabledAccountUser(t, rig, "member")
	write := rig.mint("write")
	for _, action := range []string{"lock", "unlock", "revoke-api-keys"} {
		path := fmt.Sprintf("/api/v1/users/%d/%s", user.ID, action)
		if rec := rig.do("", http.MethodPost, path, `{"reason":"admin"}`); rec.Code != http.StatusUnauthorized ||
			!strings.Contains(rec.Body.String(), ErrorAuthenticationRequired) {
			t.Fatalf("anonymous %s = %d %s, want 401", action, rec.Code, rec.Body)
		}
		if rec := rig.do(member, http.MethodPost, path, `{"reason":"admin"}`); rec.Code != http.StatusForbidden ||
			!strings.Contains(rec.Body.String(), ErrorAdministratorRequired) {
			t.Fatalf("member %s = %d %s, want 403 %s", action, rec.Code, rec.Body, ErrorAdministratorRequired)
		}
		if rec := rig.do(write, http.MethodPost, path, `{"reason":"admin"}`); rec.Code != http.StatusForbidden ||
			!strings.Contains(rec.Body.String(), "PLATFORM_TOKEN_NOT_ALLOWED") {
			t.Fatalf("platform token %s = %d %s, want 403 PLATFORM_TOKEN_NOT_ALLOWED", action, rec.Code, rec.Body)
		}
	}
	if got, err := rig.st.UserByID(user.ID); err != nil || got.LockedAt != nil {
		t.Fatalf("the refused calls changed the account: %+v %v", got, err)
	}
}

// Lock, unlock and revoke-api-keys, in literal wire JSON: the account answers
// its state, its lock, its keys (still usable while locked) and the actions
// open now; revoking answers the count and the account.
func TestLockUnlockAndRevokeWireJSON(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	user, session := disabledAccountUser(t, rig, "member")
	for _, name := range []string{"k1", "k2"} {
		if _, err := rig.st.InTenant(store.DefaultTenantID).CreateAPIKey(name, user.ID); err != nil {
			t.Fatal(err)
		}
	}

	rec := rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/lock", user.ID), `{"reason":"security","until":"2099-01-02T03:04:05+08:00"}`)
	var locked map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &locked) != nil || len(locked) != 15 || locked["state"] != "locked" {
		t.Fatalf("lock = %d %s", rec.Code, rec.Body)
	}
	assertNoSecret(t, rec.Body.String())
	// The member's session ended with the lock.
	if rec := rig.do(session, http.MethodGet, "/api/v1/auth/me", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("locked member's session = %d %s, want 401", rec.Code, rec.Body)
	}
	pinLock(t, rig)
	rec = rig.do(rig.session, http.MethodGet, "/api/v1/users", "")
	wantLocked := `{"id":2,"username":"member","display_name":"","role":"user","local_admin":false,"disabled":false,"disabled_at":null,"state":"locked",` +
		`"lock":{"reason":"security","locked_at":"2026-11-05T12:00:00Z","until":"2099-01-01T19:04:05Z"},"api_keys_active":2,"api_keys_usable":true,` +
		`"mfa_methods":[],"actions":{"can_lock":true,"can_unlock":true,"can_disable":true,"can_enable":false,"can_revoke_api_keys":true,"can_grant_admin":false,"can_revoke_admin":false,"can_reset_mfa":false},"created_at":"2026-11-01T08:00:00Z","updated_at":"2026-11-02T09:00:00Z"}`
	if !strings.Contains(rec.Body.String(), wantLocked) {
		t.Fatalf("listed locked account:\n got: %s\nwant item: %s", rec.Body, wantLocked)
	}

	rec = rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/revoke-api-keys", user.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	var revoked struct {
		Revoked int            `json:"revoked"`
		User    map[string]any `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &revoked); err != nil || revoked.Revoked != 2 || revoked.User["api_keys_active"] != float64(0) ||
		revoked.User["state"] != "locked" || strings.Count(rec.Body.String(), `"revoked"`) != 1 {
		t.Fatalf("revoke body = %s", rec.Body)
	}
	pinLock(t, rig)
	rec = rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/revoke-api-keys", user.ID), "")
	wantRevoked := `{"revoked":0,"user":{"id":2,"username":"member","display_name":"","role":"user","local_admin":false,"disabled":false,"disabled_at":null,"state":"locked",` +
		`"lock":{"reason":"security","locked_at":"2026-11-05T12:00:00Z","until":"2099-01-01T19:04:05Z"},"api_keys_active":0,"api_keys_usable":true,` +
		`"mfa_methods":[],"actions":{"can_lock":true,"can_unlock":true,"can_disable":true,"can_enable":false,"can_revoke_api_keys":false,"can_grant_admin":false,"can_revoke_admin":false,"can_reset_mfa":false},"created_at":"2026-11-01T08:00:00Z","updated_at":"2026-11-02T09:00:00Z"}}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != wantRevoked {
		t.Fatalf("revoke again = %d\n got: %s\nwant: %s", rec.Code, got, wantRevoked)
	}

	rec = rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/unlock", user.ID), "")
	var unlocked map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &unlocked) != nil || unlocked["state"] != "enabled" || unlocked["lock"] != nil {
		t.Fatalf("unlock = %d %s", rec.Code, rec.Body)
	}
	if rec := rig.do("", http.MethodPost, "/api/v1/auth/login", `{"username":"member","password":"gpuworks-test-password-2026"}`); rec.Code != http.StatusOK {
		t.Fatalf("login after the unlock = %d %s", rec.Code, rec.Body)
	}
	// Unlocking an account that is not locked answers it as it is.
	if rec := rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/unlock", user.ID), ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"state":"enabled"`) {
		t.Fatalf("unlock again = %d %s", rec.Code, rec.Body)
	}

	// Round trip of the lock request and the answer.
	var round dto.RevokedAPIKeys
	if err := json.Unmarshal([]byte(wantRevoked), &round); err != nil {
		t.Fatal(err)
	}
	if again, err := json.Marshal(round); err != nil || string(again) != wantRevoked {
		t.Fatalf("round trip:\n got: %s\nwant: %s", again, wantRevoked)
	}
	req := dto.LockUserRequest{Reason: "policy"}
	if b, _ := json.Marshal(req); string(b) != `{"reason":"policy"}` {
		t.Fatalf("lock request without an end = %s", b)
	}
}

// A lock's input is validated with codes and params: a reason outside the
// set (an empty one included) is STATE_REASON_INVALID, an end that is not
// after now ACCOUNT_LOCK_UNTIL_INVALID, a body that is not the request's
// shape 400; the last local administrator who can sign in is
// LAST_LOCAL_ADMIN. Nothing is written.
func TestLockValidation(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	user, _ := disabledAccountUser(t, rig, "member")
	admin, err := rig.st.AuthenticateUser("admin", "gpuworks-test-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	lock := fmt.Sprintf("/api/v1/users/%d/lock", user.ID)
	for _, tc := range []struct {
		path, body string
		status     int
		want       string
	}{
		{lock, `{"reason":"vacation"}`, http.StatusBadRequest,
			`{"code":"STATE_REASON_INVALID","error":"reason must be admin, policy or security","params":{"reason":"vacation"}}`},
		{lock, `{}`, http.StatusBadRequest,
			`{"code":"STATE_REASON_INVALID","error":"reason must be admin, policy or security","params":{"reason":""}}`},
		{lock, `{"reason":"admin","until":"2020-01-01T00:00:00Z"}`, http.StatusBadRequest,
			`{"code":"ACCOUNT_LOCK_UNTIL_INVALID","error":"until must be after now","params":{"until":"2020-01-01T00:00:00Z"}}`},
		{fmt.Sprintf("/api/v1/users/%d/lock", admin.ID), `{"reason":"admin"}`, http.StatusForbidden,
			`{"code":"LAST_LOCAL_ADMIN","error":"this is the last local administrator who can sign in; the platform needs one to stay reachable, so it cannot be disabled or locked"}`},
	} {
		rec := rig.do(rig.session, http.MethodPost, tc.path, tc.body)
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != tc.status || got != tc.want {
			t.Fatalf("%s %s = %d\n got: %s\nwant: %s", tc.path, tc.body, rec.Code, got, tc.want)
		}
	}
	for _, body := range []string{`{"reason":"admin","until":"tomorrow"}`, `{"reason":"admin","extra":1}`, `not json`} {
		if rec := rig.do(rig.session, http.MethodPost, lock, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("lock %s = %d %s, want 400", body, rec.Code, rec.Body)
		}
	}
	for _, id := range []uint{user.ID, admin.ID} {
		if got, err := rig.st.UserByID(id); err != nil || got.LockedAt != nil {
			t.Fatalf("account %d after the refusals = %+v %v", id, got, err)
		}
	}
}

// A missing account, an id that is not a number and an account of another
// tenant answer 404 USER_NOT_FOUND (ADR 0094 decision 4), for the lock
// routes and for disable and enable; other methods 405.
func TestLockRoutesAnswer404And405(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	elsewhere := store.User{TenantID: 2, Username: "visitor", Role: "user"}
	if err := rig.st.DB().Create(&elsewhere).Error; err != nil {
		t.Fatal(err)
	}
	// disable and enable answer in the caller's tenant too.
	for _, action := range []string{"lock", "unlock", "revoke-api-keys", "disable", "enable"} {
		for _, id := range []string{"999999", "not-a-number", fmt.Sprint(elsewhere.ID)} {
			path := "/api/v1/users/" + id + "/" + action
			rec := rig.do(rig.session, http.MethodPost, path, `{"reason":"admin"}`)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"code":"USER_NOT_FOUND"`) {
				t.Fatalf("%s = %d %s, want 404 USER_NOT_FOUND", path, rec.Code, rec.Body)
			}
		}
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			path := "/api/v1/users/2/" + action
			if rec := rig.do(rig.session, method, path, ""); rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s = %d, want 405", method, path, rec.Code)
			}
		}
	}
	if got, err := rig.st.InTenant(2).UserByID(elsewhere.ID); err != nil || got.LockedAt != nil || got.DisabledAt != nil {
		t.Fatalf("the other tenant's account = %+v %v", got, err)
	}
}

// While the platform is limited, locking an account and revoking its keys
// take access away and are served; unlocking gives it back and is refused,
// like enabling (ADR 0100 decision 6).
func TestALimitedPlatformStillLocksAndRevokes(t *testing.T) {
	limiter := newSwitchLimiter(featuregate.Full)
	rig := newTokenRig(t, func(d *Deps) { d.Extensions = ExtensionDeps{Platform: limiter} })
	t.Cleanup(func() { _ = rig.st.Close() })
	user, _ := disabledAccountUser(t, rig, "member")
	limiter.set(PlatformLimit{Access: featuregate.Locked})
	if rec := rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/lock", user.ID), `{"reason":"admin"}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"state":"locked"`) {
		t.Fatalf("limited lock = %d %s, want 200", rec.Code, rec.Body)
	}
	if rec := rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/revoke-api-keys", user.ID), ""); rec.Code != http.StatusOK {
		t.Fatalf("limited revoke = %d %s, want 200", rec.Code, rec.Body)
	}
	rec := rig.do(rig.session, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/unlock", user.ID), "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), messages.ErrorPlatformLocked) {
		t.Fatalf("limited unlock = %d %s, want 403 %s", rec.Code, rec.Body, messages.ErrorPlatformLocked)
	}
}
