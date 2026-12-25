package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The display-name routes of ADR 0135, run with:
//
//	go test -tags tenantguard ./internal/server/api -run 'TestDisplayName|TestMeSaysWhetherTheAccountNamesItself'

// An administrator names an account: the answer is the account with its
// display name, trimmed; "" clears it; a list reads it back; the DTO
// round-trips.
func TestDisplayNameAdministratorWireJSON(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	user, _ := disabledAccountUser(t, rig, "member")
	path := fmt.Sprintf("/api/v1/users/%d/display-name", user.ID)

	rec := rig.do(rig.session, http.MethodPut, path, `{"display_name":"  Mia Member "}`)
	var named map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &named) != nil || len(named) != 15 ||
		named["display_name"] != "Mia Member" || named["username"] != "member" {
		t.Fatalf("set = %d %s", rec.Code, rec.Body)
	}
	assertNoSecret(t, rec.Body.String())
	fixAccountTimes(t, rig)
	want := `{"id":2,"username":"member","display_name":"Mia Member","role":"user","local_admin":false,"disabled":false,"disabled_at":null,"state":"enabled","lock":null,"api_keys_active":0,"api_keys_usable":true,` +
		`"mfa_methods":[],"actions":{"can_lock":true,"can_unlock":false,"can_disable":true,"can_enable":false,"can_revoke_api_keys":false,"can_grant_admin":false,"can_revoke_admin":false,"can_reset_mfa":false},"created_at":"2026-11-01T08:00:00Z","updated_at":"2026-11-02T09:00:00Z"}`
	rec = rig.do(rig.session, http.MethodGet, "/api/v1/users", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("list after naming:\n got: %s\nwant item: %s", rec.Body, want)
	}
	var round dto.List[dto.User]
	if err := json.Unmarshal(rec.Body.Bytes(), &round); err != nil {
		t.Fatal(err)
	}
	if again, err := json.Marshal(round); err != nil || string(again) != strings.TrimSpace(rec.Body.String()) {
		t.Fatalf("round trip:\n got: %s\nwant: %s", again, rec.Body)
	}

	// The administrator names itself through the same route.
	if rec := rig.do(rig.session, http.MethodPut, "/api/v1/users/1/display-name", `{"display_name":"Site Admin"}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"username":"admin","display_name":"Site Admin"`) {
		t.Fatalf("naming the administrator = %d %s", rec.Code, rec.Body)
	}
	if rec := rig.do(rig.session, http.MethodPut, path, `{"display_name":""}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"username":"member","display_name":""`) {
		t.Fatalf("clearing = %d %s", rec.Code, rec.Body)
	}
}

// The administrator's route takes an administrator's login session; the
// account's own route any login session, never a platform token.
func TestDisplayNameRoutesNeedTheirSession(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	user, member := disabledAccountUser(t, rig, "member")
	admin := fmt.Sprintf("/api/v1/users/%d/display-name", user.ID)
	own := "/api/v1/auth/display-name"
	body := `{"display_name":"Mia"}`

	for _, path := range []string{admin, own} {
		if rec := rig.do("", http.MethodPut, path, body); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":"AUTHENTICATION_REQUIRED"`) {
			t.Fatalf("anonymous %s = %d %s, want 401", path, rec.Code, rec.Body)
		}
		want := `{"code":"PLATFORM_TOKEN_NOT_ALLOWED","error":"this route needs a login session; platform tokens cannot use it","params":{"scope":"write"}}`
		if rec := rig.do(rig.mint("write"), http.MethodPut, path, body); rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != want {
			t.Fatalf("platform token %s = %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := rig.do(member, http.MethodPut, admin, body); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrorAdministratorRequired) {
		t.Fatalf("member on the administrator's route = %d %s, want 403 %s", rec.Code, rec.Body, ErrorAdministratorRequired)
	}
	if got, _ := rig.st.UserByID(user.ID); got.DisplayName != "" {
		t.Fatalf("a refused request named the account %q", got.DisplayName)
	}
	// A member names itself.
	if rec := rig.do(member, http.MethodPut, own, body); rec.Code != http.StatusOK {
		t.Fatalf("member naming itself = %d %s", rec.Code, rec.Body)
	}
}

// Every refusal of the input is DISPLAY_NAME_INVALID with the limit, before
// the account is touched; a body that is not the request's is 400 too.
func TestDisplayNameValidation(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	user, member := disabledAccountUser(t, rig, "member")
	invalid := `{"code":"DISPLAY_NAME_INVALID","error":"display_name is required: text of at most 128 characters without control characters, \"\" to clear it","params":{"max":128}}`
	for _, tc := range []struct{ who, path string }{
		{rig.session, fmt.Sprintf("/api/v1/users/%d/display-name", user.ID)},
		{member, "/api/v1/auth/display-name"},
	} {
		for _, body := range []string{
			`{}`,
			`{"display_name":null}`,
			`{"display_name":"` + strings.Repeat("名", 129) + `"}`,
			`{"display_name":"Mia\nAdmin"}`,
			`{"display_name":"Mia\u0007"}`,
		} {
			rec := rig.do(tc.who, http.MethodPut, tc.path, body)
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusBadRequest || got != invalid {
				t.Fatalf("%s %.40s = %d\n got: %s\nwant: %s", tc.path, body, rec.Code, got, invalid)
			}
		}
		for _, body := range []string{`{"display_name":"Mia","extra":1}`, `{"display_name":7}`, `not json`, ``} {
			if rec := rig.do(tc.who, http.MethodPut, tc.path, body); rec.Code != http.StatusBadRequest {
				t.Fatalf("%s %q = %d %s, want 400", tc.path, body, rec.Code, rec.Body)
			}
		}
		// 128 characters after trimming are accepted.
		if rec := rig.do(tc.who, http.MethodPut, tc.path, `{"display_name":" `+strings.Repeat("名", 128)+` "}`); rec.Code != http.StatusOK {
			t.Fatalf("%s at the limit = %d %s", tc.path, rec.Code, rec.Body)
		}
	}
}

// A missing account, an id that is not a number and an account of another
// tenant answer 404 USER_NOT_FOUND; other methods answer 405.
func TestDisplayNameRoutesAnswer404And405(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	elsewhere := store.User{TenantID: 2, Username: "visitor", Role: "user"}
	if err := rig.st.DB().Create(&elsewhere).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"999999", "not-a-number", fmt.Sprint(elsewhere.ID)} {
		path := "/api/v1/users/" + id + "/display-name"
		rec := rig.do(rig.session, http.MethodPut, path, `{"display_name":"X"}`)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"code":"USER_NOT_FOUND"`) {
			t.Fatalf("%s = %d %s, want 404 USER_NOT_FOUND", path, rec.Code, rec.Body)
		}
	}
	if got, err := rig.st.InTenant(2).UserByID(elsewhere.ID); err != nil || got.DisplayName != "" {
		t.Fatalf("the other tenant's account = %+v %v", got, err)
	}
	for _, path := range []string{"/api/v1/users/1/display-name", "/api/v1/auth/display-name"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			if rec := rig.do(rig.session, method, path, ""); rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s = %d, want 405", method, path, rec.Code)
			}
		}
	}
}

// /auth/me carries the display name and whether the account names itself: a
// login session of an account linked to no external identity. The own route
// answers the same body; a linked account is refused with the code that says
// why, and an administrator can still name it.
func TestMeSaysWhetherTheAccountNamesItself(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	user, member := disabledAccountUser(t, rig, "member")
	wantMe := func(name string, may bool) string {
		return fmt.Sprintf(`{"id":%d,"username":"member","display_name":%q,"role":"user","local_admin":false,"can_set_display_name":%t,"password_policy":{"min_length":8,"max_length":128},"mfa_methods":[],"tenant":{"id":1,"slug":"default","name":"Default","sign_in_path":"/login"}}`, user.ID, name, may)
	}
	if rec := rig.do(member, http.MethodGet, "/api/v1/auth/me", ""); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != wantMe("", true) {
		t.Fatalf("me = %d\n got: %s\nwant: %s", rec.Code, rec.Body, wantMe("", true))
	}
	rec := rig.do(member, http.MethodPut, "/api/v1/auth/display-name", `{"display_name":" Mia "}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != wantMe("Mia", true) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("own set = %d %v\n got: %s\nwant: %s", rec.Code, rec.Header(), rec.Body, wantMe("Mia", true))
	}
	var round dto.Me
	if err := json.Unmarshal(rec.Body.Bytes(), &round); err != nil {
		t.Fatal(err)
	}
	if again, err := json.Marshal(round); err != nil || string(again) != strings.TrimSpace(rec.Body.String()) {
		t.Fatalf("round trip:\n got: %s\nwant: %s", again, rec.Body)
	}
	if rec := rig.do(member, http.MethodGet, "/api/v1/auth/me", ""); strings.TrimSpace(rec.Body.String()) != wantMe("Mia", true) {
		t.Fatalf("me after naming = %s", rec.Body)
	}

	// A platform token reads the name but cannot name the account.
	token, _, err := rig.st.InTenant(store.DefaultTenantID).CreatePlatformToken(user.ID, "member-ci", store.PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec := rig.do(token, http.MethodGet, "/api/v1/auth/me", ""); strings.TrimSpace(rec.Body.String()) != wantMe("Mia", false) {
		t.Fatalf("me with a platform token = %s, want %s", rec.Body, wantMe("Mia", false))
	}

	if _, err := rig.st.LinkIdentity(user.ID, "acme", "corp:1"); err != nil {
		t.Fatal(err)
	}
	if rec := rig.do(member, http.MethodGet, "/api/v1/auth/me", ""); strings.TrimSpace(rec.Body.String()) != wantMe("Mia", false) {
		t.Fatalf("me of a linked account = %s, want %s", rec.Body, wantMe("Mia", false))
	}
	rec = rig.do(member, http.MethodPut, "/api/v1/auth/display-name", `{"display_name":"Mia M"}`)
	want := `{"code":"DISPLAY_NAME_SET_BY_IDENTITY_SOURCE","error":"this account is linked to an identity source, which decides its display name; an administrator can change it"}`
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusForbidden || got != want {
		t.Fatalf("a linked account naming itself = %d\n got: %s\nwant: %s", rec.Code, got, want)
	}
	if rec := rig.do(rig.session, http.MethodPut, fmt.Sprintf("/api/v1/users/%d/display-name", user.ID), `{"display_name":"Mia M"}`); rec.Code != http.StatusOK {
		t.Fatalf("the administrator naming a linked account = %d %s", rec.Code, rec.Body)
	}
	if rec := rig.do(member, http.MethodGet, "/api/v1/auth/me", ""); strings.TrimSpace(rec.Body.String()) != wantMe("Mia M", false) {
		t.Fatalf("me after the administrator named it = %s", rec.Body)
	}
}

// A display name is a change: refused while the platform is limited to
// read-only or locked, served while it only refuses growth.
func TestDisplayNameIsRefusedUnderAPlatformLimit(t *testing.T) {
	limiter := newSwitchLimiter(featuregate.Full)
	rig := newTokenRig(t, func(d *Deps) { d.Extensions = ExtensionDeps{Platform: limiter} })
	t.Cleanup(func() { _ = rig.st.Close() })
	user, member := disabledAccountUser(t, rig, "member")
	admin := fmt.Sprintf("/api/v1/users/%d/display-name", user.ID)
	for access, code := range map[featuregate.Access]string{featuregate.ReadOnly: messages.ErrorPlatformReadOnly, featuregate.Locked: messages.ErrorPlatformLocked} {
		limiter.set(PlatformLimit{Access: access})
		for _, tc := range []struct{ who, path string }{{rig.session, admin}, {member, "/api/v1/auth/display-name"}} {
			if rec := rig.do(tc.who, http.MethodPut, tc.path, `{"display_name":"Mia"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), code) {
				t.Fatalf("%s while %v = %d %s, want 403 %s", tc.path, access, rec.Code, rec.Body, code)
			}
		}
	}
	limiter.set(PlatformLimit{Access: featuregate.Full, Growth: messages.NewProductError("GROWTH_REFUSED_FOR_TEST", "no growth", nil)})
	if rec := rig.do(rig.session, http.MethodPut, admin, `{"display_name":"Mia"}`); rec.Code != http.StatusOK {
		t.Fatalf("naming while growth is refused = %d %s", rec.Code, rec.Body)
	}
}

// Both writes are logged as display_name with the actor and the account,
// never with the name.
func TestDisplayNameChangesAreLoggedWithoutTheName(t *testing.T) {
	var logs bytes.Buffer
	rig := newTokenRig(t, func(d *Deps) { d.Log = slog.New(slog.NewJSONHandler(&logs, nil)) })
	t.Cleanup(func() { _ = rig.st.Close() })
	user, member := disabledAccountUser(t, rig, "member")
	if rec := rig.do(rig.session, http.MethodPut, fmt.Sprintf("/api/v1/users/%d/display-name", user.ID), `{"display_name":"Secret Alias"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	if rec := rig.do(member, http.MethodPut, "/api/v1/auth/display-name", `{"display_name":"Hidden Alias"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	type entry struct {
		Msg    string `json:"msg"`
		Action string `json:"action"`
		Actor  uint   `json:"actor_user_id"`
		Target uint   `json:"target_user_id"`
		Tenant uint   `json:"tenant_id"`
	}
	var got []entry
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var e entry
		if json.Unmarshal([]byte(line), &e) == nil && e.Msg == "account changed" {
			got = append(got, e)
		}
	}
	want := []entry{{"account changed", "display_name", 1, user.ID, 1}, {"account changed", "display_name", user.ID, user.ID, 1}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("logs:\n got %+v\nwant %+v", got, want)
	}
	if strings.Contains(logs.String(), "Alias") {
		t.Fatalf("a display name reached the log: %s", logs.String())
	}
}
