package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestGrantAndRevokeAdmin|TestTheDefaultTenantsRolesAreFixedOverTheWire|TestALimitedPlatformStillRevokesAdmin' ./internal/server/api/

// pinTimes sets the account's created_at and updated_at, so its answer can
// be compared byte for byte.
func pinTimes(t *testing.T, st *store.Store, id uint) {
	t.Helper()
	at := map[string]any{"created_at": time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), "updated_at": time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	if err := st.DB().Model(&store.User{}).Where("id = ?", id).Updates(at).Error; err != nil {
		t.Fatal(err)
	}
}

func workerJSON(id uint, role string) string {
	admin := role == auth.RoleAdmin
	return fmt.Sprintf(`{"id":%d,"username":"worker","display_name":"","role":"%s","local_admin":false,"disabled":false,"disabled_at":null,"state":"enabled",`+
		`"lock":null,"api_keys_active":0,"api_keys_usable":true,"mfa_methods":[],`+
		`"actions":{"can_lock":true,"can_unlock":false,"can_disable":true,"can_enable":false,"can_revoke_api_keys":false,"can_grant_admin":%t,"can_revoke_admin":%t,"can_reset_mfa":false},`+
		`"created_at":"2026-12-01T08:00:00Z","updated_at":"2026-12-02T09:00:00Z"}`, id, role, !admin, admin)
}

// A tenant administrator grants and revokes the administrator role in its
// own tenant, and a platform administrator does it there with ?tenant_id=
// (ADR 0136 decisions 1 and 2). Each answers the account with the role it
// now has and the change then open; asking for the role an account already
// has answers it unchanged. The account's next request carries the new
// role. A member is refused for the level, an anonymous caller is not
// authenticated, another tenant's account is not found, and a tenant
// administrator naming a tenant is refused the action.
func TestGrantAndRevokeAdminWireJSON(t *testing.T) {
	rig := newUsersTenantRig(t)
	worker := itoa(rig.worker.ID)
	workerC := sessionCookie(t, rig.st, rig.worker)

	for _, c := range []struct {
		caller        *http.Cookie
		query, change string
		role          string
	}{
		{rig.bossC, "", "grant-admin", auth.RoleAdmin},
		{rig.bossC, "", "grant-admin", auth.RoleAdmin},
		{rig.bossC, "", "revoke-admin", "user"},
		{rig.bossC, "", "revoke-admin", "user"},
		{rig.admin, "?tenant_id=2", "grant-admin", auth.RoleAdmin},
		{rig.admin, "?tenant_id=2", "revoke-admin", "user"},
	} {
		rec := tenantRequest(rig.router, http.MethodPost, "/api/v1/users/"+worker+"/"+c.change+c.query, c.caller, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s%s = %d %s", c.change, c.query, rec.Code, rec.Body)
		}
		pinTimes(t, rig.st, rig.worker.ID)
		// The same change again writes nothing, so the pinned times stay.
		rec = tenantRequest(rig.router, http.MethodPost, "/api/v1/users/"+worker+"/"+c.change+c.query, c.caller, "")
		if want := workerJSON(rig.worker.ID, c.role); rec.Code != http.StatusOK || rec.Body.String() != want+"\n" {
			t.Fatalf("%s%s again = %d\n got %s\nwant %s", c.change, c.query, rec.Code, rec.Body, want)
		}
		// The worker's own session reads its role from its row.
		me := tenantRequest(rig.router, http.MethodGet, "/api/v1/users", workerC, "")
		if wantCode := map[string]int{auth.RoleAdmin: http.StatusOK, "user": http.StatusForbidden}[c.role]; me.Code != wantCode {
			t.Fatalf("the worker's GET /users after %s = %d %s, want %d", c.change, me.Code, me.Body, wantCode)
		}
	}

	for name, c := range map[string]struct {
		caller *http.Cookie
		path   string
		status int
		want   string
	}{
		"a member": {rig.aliceC, "/api/v1/users/" + worker + "/grant-admin", http.StatusForbidden,
			`{"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}`},
		"anonymous": {nil, "/api/v1/users/" + worker + "/grant-admin", http.StatusUnauthorized,
			`{"code":"AUTHENTICATION_REQUIRED","error":"authentication required"}`},
		"another tenant's account": {rig.bossC, "/api/v1/users/" + itoa(rig.alice.ID) + "/grant-admin", http.StatusNotFound,
			`{"code":"USER_NOT_FOUND","error":"no account has this id","params":{"id":` + itoa(rig.alice.ID) + `}}`},
		"the platform administrator without tenant_id": {rig.admin, "/api/v1/users/" + worker + "/revoke-admin", http.StatusNotFound,
			`{"code":"USER_NOT_FOUND","error":"no account has this id","params":{"id":` + worker + `}}`},
		"a tenant administrator naming its tenant": {rig.bossC, "/api/v1/users/" + worker + "/grant-admin?tenant_id=2", http.StatusForbidden,
			`{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"users.manage"}}`},
		"a missing account": {rig.bossC, "/api/v1/users/999999/revoke-admin", http.StatusNotFound,
			`{"code":"USER_NOT_FOUND","error":"no account has this id","params":{"id":999999}}`},
		"an id that is no number": {rig.bossC, "/api/v1/users/worker/grant-admin", http.StatusNotFound,
			`{"code":"USER_NOT_FOUND","error":"no resource has this id"}`},
	} {
		rec := sessionRequest(rig.router, http.MethodPost, c.path, nil, "")
		if c.caller != nil {
			rec = tenantRequest(rig.router, http.MethodPost, c.path, c.caller, "")
		}
		if rec.Code != c.status || rec.Body.String() != c.want+"\n" {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body, c.status, c.want)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		for _, change := range []string{"grant-admin", "revoke-admin"} {
			if rec := tenantRequest(rig.router, method, "/api/v1/users/"+worker+"/"+change, rig.bossC, ""); rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, change, rec.Code)
			}
		}
	}
	if u, err := rig.st.InTenant(2).UserByID(rig.worker.ID); err != nil || u.Role != "user" {
		t.Fatalf("the worker after the refusals = %+v, %v", u, err)
	}
	if u, err := rig.st.UserByID(rig.alice.ID); err != nil || u.Role != "user" {
		t.Fatalf("alice after tenant 2's grant = %+v, %v", u, err)
	}
}

// In the default tenant both routes answer 409 PLATFORM_ADMIN_ROLE_FIXED for
// any of its accounts, the local administrator included, whoever asks
// (with ?tenant_id=1 too), and change nothing; the user list offers neither
// change there.
func TestTheDefaultTenantsRolesAreFixedOverTheWire(t *testing.T) {
	rig := newUsersTenantRig(t)
	for _, id := range []uint{1, rig.alice.ID} {
		before, err := rig.st.UserByID(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/grant-admin", "/revoke-admin", "/grant-admin?tenant_id=1", "/revoke-admin?tenant_id=1"} {
			rec := tenantRequest(rig.router, http.MethodPost, "/api/v1/users/"+itoa(id)+path, rig.admin, "")
			want := `{"code":"PLATFORM_ADMIN_ROLE_FIXED","error":"the default tenant's administrators are the platform administrators, so no role of its accounts can be changed","params":{"id":` + itoa(id) + `}}`
			if rec.Code != http.StatusConflict || rec.Body.String() != want+"\n" {
				t.Errorf("%s on %s = %d %s, want 409 %s", path, before.Username, rec.Code, rec.Body, want)
			}
		}
		after, err := rig.st.UserByID(id)
		if err != nil || after.Role != before.Role || after.LocalAdmin != before.LocalAdmin || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("%s after the refusals = %+v, want %+v", before.Username, after, before)
		}
	}
	rec := tenantRequest(rig.router, http.MethodGet, "/api/v1/users", rig.admin, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"can_grant_admin":true`) || strings.Contains(rec.Body.String(), `"can_revoke_admin":true`) {
		t.Fatalf("the default tenant's list offers a role change: %d %s", rec.Code, rec.Body)
	}
}

// While the platform is limited, revoking an administrator takes access
// away and is served; granting gives it and is refused (ADR 0100 decision
// 6, ADR 0136 decision 1.1).
func TestALimitedPlatformStillRevokesAdmin(t *testing.T) {
	limiter := newSwitchLimiter(featuregate.Full)
	rig := newTokenRig(t, func(d *Deps) { d.Extensions = ExtensionDeps{Platform: limiter} })
	t.Cleanup(func() { _ = rig.st.Close() })
	if err := rig.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	worker := store.User{TenantID: 2, Username: "worker", Role: auth.RoleAdmin}
	if err := rig.st.DB().Create(&worker).Error; err != nil {
		t.Fatal(err)
	}
	limiter.set(PlatformLimit{Access: featuregate.Locked})
	path := fmt.Sprintf("/api/v1/users/%d/%%s?tenant_id=2", worker.ID)
	if rec := rig.do(rig.session, http.MethodPost, fmt.Sprintf(path, "revoke-admin"), ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"role":"user"`) {
		t.Fatalf("limited revoke = %d %s, want 200", rec.Code, rec.Body)
	}
	rec := rig.do(rig.session, http.MethodPost, fmt.Sprintf(path, "grant-admin"), "")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), messages.ErrorPlatformLocked) {
		t.Fatalf("limited grant = %d %s, want 403 %s", rec.Code, rec.Body, messages.ErrorPlatformLocked)
	}
	if u, err := rig.st.InTenant(2).UserByID(worker.ID); err != nil || u.Role != "user" {
		t.Fatalf("the worker after the refused grant = %+v, %v", u, err)
	}
}
