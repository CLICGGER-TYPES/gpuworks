package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestCreateUser|TestResetUserPassword|TestLocalAccountsWhereOnlyLocalAdministratorsHavePasswords|TestALimitedPlatformRefusesNewAccountsAndPasswords' ./internal/server/api/

// createdUser decodes a created account and checks the keys and values a
// new member always has, with the grant of the administrator role offered
// outside the default tenant only; the id and times are the server's.
func createdUser(t *testing.T, body []byte, username, displayName string, tenant store.TenantID) uint {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	want := map[string]any{
		"username": username, "display_name": displayName, "role": "user", "local_admin": false, "disabled": false, "disabled_at": nil,
		"state": "enabled", "lock": nil, "api_keys_active": float64(0), "api_keys_usable": true, "mfa_methods": []any{},
		"actions": map[string]any{"can_lock": true, "can_unlock": false, "can_disable": true, "can_enable": false, "can_revoke_api_keys": false,
			"can_grant_admin": tenant != store.DefaultTenantID, "can_revoke_admin": false, "can_reset_mfa": false},
	}
	if len(got) != 15 {
		t.Fatalf("created account has %d keys: %s", len(got), body)
	}
	for k, v := range want {
		gotV := got[k]
		if k == "actions" {
			actions, _ := gotV.(map[string]any)
			if len(actions) != len(v.(map[string]any)) {
				t.Fatalf("created account actions = %v: %s", actions, body)
			}
			for ak, av := range v.(map[string]any) {
				if actions[ak] != av {
					t.Fatalf("created account %s = %v, want %v: %s", ak, actions[ak], av, body)
				}
			}
			continue
		}
		if fmt.Sprint(gotV) != fmt.Sprint(v) {
			t.Fatalf("created account %s = %v, want %v: %s", k, gotV, v, body)
		}
	}
	for _, k := range []string{"created_at", "updated_at"} {
		if s, _ := got[k].(string); s == "" {
			t.Fatalf("created account without %s: %s", k, body)
		}
	}
	return uint(got["id"].(float64))
}

// A tenant administrator creates members of its own tenant, and a platform
// administrator creates them in the tenant ?tenant_id= names or its own
// (ADR 0136 decision 1.3): 201 with the account, always a member, with its
// local password when one is given and none otherwise. A username is
// unique within its tenant only. Bad input is refused by its code and
// creates nothing; a member, an anonymous caller and a tenant
// administrator naming a tenant are refused.
func TestCreateUserWireJSON(t *testing.T) {
	rig := newUsersTenantRig(t)
	rec := tenantRequest(rig.router, http.MethodPost, "/api/v1/users", rig.bossC, `{"username":"newbie","password":"newbie-password-2026","display_name":"New Bie"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("boss creating newbie = %d %s", rec.Code, rec.Body)
	}
	newbie := createdUser(t, rec.Body.Bytes(), "newbie", "New Bie", 2)
	assertNoSecret(t, rec.Body.String())
	if u, err := rig.st.InTenant(2).AuthenticateUser("newbie", "newbie-password-2026"); err != nil || u.ID != newbie {
		t.Fatalf("newbie signing in to tenant 2 = %+v, %v", u, err)
	}
	if _, err := rig.st.AuthenticateUser("newbie", "newbie-password-2026"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("newbie in the default tenant = %v, want not found", err)
	}

	rec = tenantRequest(rig.router, http.MethodPost, "/api/v1/users?tenant_id=2", rig.admin, `{"username":"linked-only"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("the platform administrator creating in tenant 2 = %d %s", rec.Code, rec.Body)
	}
	linked := createdUser(t, rec.Body.Bytes(), "linked-only", "", 2)
	if u, err := rig.st.InTenant(2).UserByID(linked); err != nil || u.PasswordHash != "" {
		t.Fatalf("an account made without a password = %+v, %v", u, err)
	}
	// worker is tenant 2's; the default tenant may have its own.
	rec = tenantRequest(rig.router, http.MethodPost, "/api/v1/users", rig.admin, `{"username":"worker"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("the platform administrator creating worker in its own tenant = %d %s", rec.Code, rec.Body)
	}
	if u, err := rig.st.InTenant(store.DefaultTenantID).UserByID(createdUser(t, rec.Body.Bytes(), "worker", "", store.DefaultTenantID)); err != nil || u.TenantID != store.DefaultTenantID {
		t.Fatalf("the default tenant's worker = %+v, %v", u, err)
	}

	long := strings.Repeat("a", 65)
	for name, c := range map[string]struct {
		caller *http.Cookie
		path   string
		body   string
		status int
		want   string
	}{
		"a taken username": {rig.bossC, "/api/v1/users", `{"username":"worker"}`, http.StatusConflict,
			`{"code":"IDENTITY_USERNAME_TAKEN","error":"another account of the tenant has this username","params":{"username":"worker"}}`},
		"no username": {rig.bossC, "/api/v1/users", `{"password":"newbie-password-2026"}`, http.StatusBadRequest,
			`{"code":"USERNAME_INVALID","error":"username must be 1 to 64 characters of plain text without surrounding white space","params":{"max":64}}`},
		"a padded username": {rig.bossC, "/api/v1/users", `{"username":" pad"}`, http.StatusBadRequest,
			`{"code":"USERNAME_INVALID","error":"username must be 1 to 64 characters of plain text without surrounding white space","params":{"max":64}}`},
		"a long username": {rig.bossC, "/api/v1/users", `{"username":"` + long + `"}`, http.StatusBadRequest,
			`{"code":"USERNAME_INVALID","error":"username must be 1 to 64 characters of plain text without surrounding white space","params":{"max":64}}`},
		"an invisible character": {rig.bossC, "/api/v1/users", `{"username":"a\u200bb"}`, http.StatusBadRequest,
			`{"code":"USERNAME_INVALID","error":"username must be 1 to 64 characters of plain text without surrounding white space","params":{"max":64}}`},
		"a short password": {rig.bossC, "/api/v1/users", `{"username":"shorty","password":"short"}`, http.StatusBadRequest, ""},
		"a bad display name": {rig.bossC, "/api/v1/users", `{"username":"named","display_name":"a\u0007b"}`, http.StatusBadRequest,
			`{"code":"DISPLAY_NAME_INVALID","error":"display_name is required: text of at most 128 characters without control characters, \"\" to clear it","params":{"max":128}}`},
		"a member": {rig.aliceC, "/api/v1/users", `{"username":"sneaky"}`, http.StatusForbidden,
			`{"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}`},
		"a tenant administrator naming a tenant": {rig.bossC, "/api/v1/users?tenant_id=2", `{"username":"sneaky"}`, http.StatusForbidden,
			`{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"users.manage"}}`},
		"a tenant that does not exist": {rig.admin, "/api/v1/users?tenant_id=9", `{"username":"sneaky"}`, http.StatusNotFound,
			`{"code":"TENANT_NOT_FOUND","error":"no tenant has this id","params":{"tenant_id":9}}`},
	} {
		rec := tenantRequest(rig.router, http.MethodPost, c.path, c.caller, c.body)
		if rec.Code != c.status || (c.want != "" && rec.Body.String() != c.want+"\n") {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, c.status, c.want)
		}
		if c.want == "" && codeOfBody(rec) != ErrorPasswordLength {
			t.Errorf("%s: %s, want %s", name, rec.Body, ErrorPasswordLength)
		}
	}
	if rec := sessionRequest(rig.router, http.MethodPost, "/api/v1/users", nil, ""); rec.Code != http.StatusUnauthorized || codeOfBody(rec) != ErrorAuthenticationRequired {
		t.Fatalf("anonymous create = %d %s", rec.Code, rec.Body)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch} {
		if rec := tenantRequest(rig.router, method, "/api/v1/users", rig.bossC, ""); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /users = %d, want 405", method, rec.Code)
		}
	}
	for _, tenant := range []store.TenantID{store.DefaultTenantID, 2} {
		names := usernamesIn(t, rig.st, tenant)
		for _, name := range []string{"shorty", "named", "sneaky", " pad", long} {
			if names[name] {
				t.Errorf("a refused create made %q in tenant %d", name, tenant)
			}
		}
	}
}

// usernamesIn is the set of the tenant's usernames.
func usernamesIn(t *testing.T, st *store.Store, tenant store.TenantID) map[string]bool {
	t.Helper()
	rows, err := st.InTenant(tenant).ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, u := range rows {
		out[u.Username] = true
	}
	return out
}

// An administrator sets another account's password in its tenant, and a
// platform administrator in the tenant ?tenant_id= names: 200 with the
// account, whose sessions end and whose new password signs in. One's own
// password is refused (it changes with the current one), as are a local
// administrator's, another tenant's account, a weak password, a member and
// a tenant administrator naming a tenant. The account refusals come before
// the password is judged.
func TestResetUserPasswordWireJSON(t *testing.T) {
	rig := newUsersTenantRig(t)
	keeper := createAccount(t, rig.st, store.DefaultTenantID, "keeper", auth.RoleAdmin)
	if err := rig.st.DB().Model(keeper).Update("local_admin", true).Error; err != nil {
		t.Fatal(err)
	}
	workerC := sessionCookie(t, rig.st, rig.worker)
	path := "/api/v1/users/" + itoa(rig.worker.ID) + "/password"
	pinTimes(t, rig.st, rig.worker.ID)
	rec := tenantRequest(rig.router, http.MethodPost, path, rig.bossC, `{"password":"reset-by-boss-2026"}`)
	var got map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got["username"] != "worker" || got["updated_at"] == "2026-12-02T09:00:00Z" || len(got) != 15 {
		t.Fatalf("boss resetting worker's password = %d %s", rec.Code, rec.Body)
	}
	assertNoSecret(t, rec.Body.String())
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	if me := tenantRequest(rig.router, http.MethodGet, "/api/v1/auth/me", workerC, ""); me.Code != http.StatusUnauthorized {
		t.Fatalf("the worker's session after the reset = %d %s, want 401", me.Code, me.Body)
	}
	if _, err := rig.st.InTenant(2).AuthenticateUser("worker", "reset-by-boss-2026"); err != nil {
		t.Fatalf("the worker's new password: %v", err)
	}
	if rec := tenantRequest(rig.router, http.MethodPost, path+"?tenant_id=2", rig.admin, `{"password":"reset-by-platform-2026"}`); rec.Code != http.StatusOK {
		t.Fatalf("the platform administrator's reset = %d %s", rec.Code, rec.Body)
	}
	if _, err := rig.st.InTenant(2).AuthenticateUser("worker", "reset-by-platform-2026"); err != nil {
		t.Fatalf("the worker's password after the platform administrator's reset: %v", err)
	}

	for name, c := range map[string]struct {
		caller *http.Cookie
		path   string
		body   string
		status int
		want   string
	}{
		"one's own": {rig.bossC, "/api/v1/users/" + itoa(rig.boss.ID) + "/password", `{"password":"reset-own-2026-x"}`, http.StatusConflict,
			`{"code":"OWN_PASSWORD_RESET","error":"change your own password with the current one (POST /api/v1/auth/password)"}`},
		"the platform administrator's own": {rig.admin, "/api/v1/users/1/password", `{"password":"reset-own-2026-x"}`, http.StatusConflict,
			`{"code":"OWN_PASSWORD_RESET","error":"change your own password with the current one (POST /api/v1/auth/password)"}`},
		"one's own with a weak password": {rig.bossC, "/api/v1/users/" + itoa(rig.boss.ID) + "/password", `{"password":"short"}`, http.StatusConflict,
			`{"code":"OWN_PASSWORD_RESET","error":"change your own password with the current one (POST /api/v1/auth/password)"}`},
		"another local administrator's": {rig.admin, "/api/v1/users/" + itoa(keeper.ID) + "/password", `{"password":"takeover-2026-x"}`, http.StatusConflict,
			`{"code":"LOCAL_ADMIN_PASSWORD_RESET","error":"a local administrator changes its own password, or an operator resets it with gpuworks reset-password","params":{"id":` + itoa(keeper.ID) + `}}`},
		"a missing account with a weak password": {rig.bossC, "/api/v1/users/999999/password", `{"password":"short"}`, http.StatusNotFound,
			`{"code":"USER_NOT_FOUND","error":"no account has this id","params":{"id":999999}}`},
		"another tenant's account": {rig.bossC, "/api/v1/users/" + itoa(rig.alice.ID) + "/password", `{"password":"takeover-2026-x"}`, http.StatusNotFound,
			`{"code":"USER_NOT_FOUND","error":"no account has this id","params":{"id":` + itoa(rig.alice.ID) + `}}`},
		"the default tenant's account named in tenant 2": {rig.admin, "/api/v1/users/" + itoa(rig.alice.ID) + "/password?tenant_id=2", `{"password":"takeover-2026-x"}`, http.StatusNotFound,
			`{"code":"USER_NOT_FOUND","error":"no account has this id","params":{"id":` + itoa(rig.alice.ID) + `}}`},
		"a member": {rig.aliceC, "/api/v1/users/1/password", `{"password":"takeover-2026-x"}`, http.StatusForbidden,
			`{"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}`},
		"a tenant administrator naming a tenant": {rig.bossC, path + "?tenant_id=2", `{"password":"takeover-2026-x"}`, http.StatusForbidden,
			`{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"users.manage"}}`},
	} {
		rec := tenantRequest(rig.router, http.MethodPost, c.path, c.caller, c.body)
		if rec.Code != c.status || rec.Body.String() != c.want+"\n" {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, c.status, c.want)
		}
	}
	if rec := tenantRequest(rig.router, http.MethodPost, path, rig.bossC, `{"password":"short"}`); rec.Code != http.StatusBadRequest || codeOfBody(rec) != ErrorPasswordLength {
		t.Fatalf("a short password = %d %s", rec.Code, rec.Body)
	}
	if _, err := rig.st.InTenant(store.DefaultTenantID).AuthenticateUser("alice", "tenant-account-password-2026"); err != nil {
		t.Fatalf("alice's password after the refusals: %v", err)
	}
	if _, err := rig.st.InTenant(2).AuthenticateUser("boss", "tenant-account-password-2026"); err != nil {
		t.Fatalf("boss's password after the refusals: %v", err)
	}
	if _, err := rig.st.AuthenticateUser("keeper", "tenant-account-password-2026"); err != nil {
		t.Fatalf("the local administrator's password after the refusal: %v", err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		if rec := tenantRequest(rig.router, method, path, rig.bossC, ""); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", method, path, rec.Code)
		}
	}
	if rec := tenantRequest(rig.router, http.MethodPost, "/api/v1/users/999999/password", rig.bossC, `{"password":"missing-2026-xx"}`); rec.Code != http.StatusNotFound || codeOfBody(rec) != ErrorUserNotFound {
		t.Fatalf("a missing account = %d %s", rec.Code, rec.Body)
	}
}

// Where only local administrators have a password, an account is still
// created without one, but neither route sets a password: 409
// LOCAL_PASSWORD_DISABLED, and nothing is written.
func TestLocalAccountsWhereOnlyLocalAdministratorsHavePasswords(t *testing.T) {
	rig := newUsersTenantRig(t)
	router := Router(Deps{Store: rig.st, Bus: rig.st.Bus}, auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin})
	want := `{"code":"LOCAL_PASSWORD_DISABLED","error":"this server signs users in through an identity source; only local administrators have a password"}`
	for path, body := range map[string]string{
		"/api/v1/users": `{"username":"pw","password":"some-password-2026"}`,
		"/api/v1/users/" + itoa(rig.worker.ID) + "/password": `{"password":"some-password-2026"}`,
	} {
		rec := tenantRequest(router, http.MethodPost, path, rig.bossC, body)
		if rec.Code != http.StatusConflict || rec.Body.String() != want+"\n" {
			t.Errorf("%s = %d %s, want 409 %s", path, rec.Code, rec.Body, want)
		}
	}
	if _, err := rig.st.InTenant(2).AuthenticateUser("worker", "tenant-account-password-2026"); err != nil {
		t.Fatalf("worker's password after the refusal: %v", err)
	}
	if usernamesIn(t, rig.st, 2)["pw"] {
		t.Fatal("the refused create made the account")
	}
	if rec := tenantRequest(router, http.MethodPost, "/api/v1/users", rig.bossC, `{"username":"sso-only"}`); rec.Code != http.StatusCreated {
		t.Fatalf("an account without a password = %d %s", rec.Code, rec.Body)
	}
}

// While the platform is limited, creating an account and setting a
// password give access and are refused.
func TestALimitedPlatformRefusesNewAccountsAndPasswords(t *testing.T) {
	limiter := newSwitchLimiter(featuregate.Full)
	rig := newTokenRig(t, func(d *Deps) { d.Extensions = ExtensionDeps{Platform: limiter}; d.Bus = bus.New() })
	t.Cleanup(func() { _ = rig.st.Close() })
	member := store.User{TenantID: store.DefaultTenantID, Username: "member", Role: "user"}
	if err := rig.st.DB().Create(&member).Error; err != nil {
		t.Fatal(err)
	}
	limiter.set(PlatformLimit{Access: featuregate.Locked})
	for path, body := range map[string]string{
		"/api/v1/users": `{"username":"limited"}`,
		"/api/v1/users/" + itoa(member.ID) + "/password": `{"password":"limited-password-2026"}`,
	} {
		rec := rig.do(rig.session, http.MethodPost, path, body)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), messages.ErrorPlatformLocked) {
			t.Errorf("limited %s = %d %s, want 403 %s", path, rec.Code, rec.Body, messages.ErrorPlatformLocked)
		}
	}
	if usernamesIn(t, rig.st, store.DefaultTenantID)["limited"] {
		t.Fatal("a refused create made the account")
	}
}
