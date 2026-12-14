package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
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
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantState|TestADisabledTenant|TestALimitedPlatform.*TenantState' ./internal/server/api/

// disabledAtRE stands for a disable's time, which the server sets.
var disabledAtRE = regexp.MustCompile(`"disabled_at":"[^"]+"`)

func (rig *tenantsRig) doState(method, path string, cookie *http.Cookie, body string) (int, string) {
	code, got := rig.do(method, path, cookie, body)
	return code, disabledAtRE.ReplaceAllString(got, `"disabled_at":"T"`)
}

const (
	secondDisabledJSON = `{"id":2,"slug":"second","name":"Second","state":"disabled","disable":{"reason":"policy","disabled_at":"T"},"created_at":"T","sign_in_path":"/t/second/login","actions":{"can_rename":true,"can_disable":false,"can_enable":true}}`
	tenantDisabledJSON = `{"code":"TENANT_DISABLED","error":"this tenant is disabled; ask a platform administrator to enable it"}`
)

// A platform administrator disables a tenant with a reason and enables it
// again; each answers the tenant as it is now, and a repeated one answers
// it unchanged (the first disable's reason and time are kept). The default
// tenant cannot be disabled, a reason outside the closed set and a body
// key the route does not take are refused, and missing ids and methods the
// routes do not take are answered literally.
func TestTenantStateRoutesWireJSON(t *testing.T) {
	rig := newTenantsRig(t)
	want := func(method, path, body string, status int, wantBody string) {
		t.Helper()
		code, got := rig.doState(method, path, rig.admin, body)
		if code != status || got != wantBody+"\n" {
			t.Fatalf("%s %s %s = %d %s, want %d %s", method, path, body, code, got, status, wantBody)
		}
	}
	want(http.MethodPost, "/api/v1/tenants/2/disable", `{"reason":"policy"}`, http.StatusOK, secondDisabledJSON)
	first, err := rig.st.TenantByID(context.Background(), 2)
	if err != nil || first.Disabled == nil {
		t.Fatalf("tenant 2 = %+v %v", first, err)
	}
	want(http.MethodPost, "/api/v1/tenants/2/disable", `{"reason":"security"}`, http.StatusOK, secondDisabledJSON)
	if again, err := rig.st.TenantByID(context.Background(), 2); err != nil || !again.Disabled.Since.Equal(first.Disabled.Since) {
		t.Fatalf("a second disable moved the time: %+v %v", again, err)
	}
	want(http.MethodGet, "/api/v1/tenants/2", "", http.StatusOK, secondDisabledJSON)
	want(http.MethodPost, "/api/v1/tenants/2/enable", "", http.StatusOK, secondTenantJSON)
	want(http.MethodPost, "/api/v1/tenants/2/enable", "", http.StatusOK, secondTenantJSON)

	const reasonInvalid = `{"code":"STATE_REASON_INVALID","error":"reason must be admin, policy or security","params":{"reason":%q}}`
	for name, c := range map[string]struct {
		method, path, body string
		status             int
		want               string
	}{
		"the default tenant": {http.MethodPost, "/api/v1/tenants/1/disable", `{"reason":"admin"}`, http.StatusConflict,
			`{"code":"TENANT_DEFAULT_PROTECTED","error":"the default tenant cannot be disabled"}`},
		"a reason outside the set": {http.MethodPost, "/api/v1/tenants/2/disable", `{"reason":"billing"}`, http.StatusBadRequest,
			strings.Replace(reasonInvalid, "%q", `"billing"`, 1)},
		"no reason": {http.MethodPost, "/api/v1/tenants/2/disable", `{}`, http.StatusBadRequest,
			strings.Replace(reasonInvalid, "%q", `""`, 1)},
		"an unknown key":          {http.MethodPost, "/api/v1/tenants/2/disable", `{"reason":"admin","until":"tomorrow"}`, http.StatusBadRequest, ""},
		"disabling a missing one": {http.MethodPost, "/api/v1/tenants/99/disable", `{"reason":"admin"}`, http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this id","params":{"tenant_id":99}}`},
		"enabling a missing one":  {http.MethodPost, "/api/v1/tenants/99/enable", "", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this id","params":{"tenant_id":99}}`},
		"an id that is no id":     {http.MethodPost, "/api/v1/tenants/second/disable", `{"reason":"admin"}`, http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no resource has this id"}`},
		"reading the disable":     {http.MethodGet, "/api/v1/tenants/2/disable", "", http.StatusMethodNotAllowed, ""},
		"deleting the enable":     {http.MethodDelete, "/api/v1/tenants/2/enable", "", http.StatusMethodNotAllowed, ""},
	} {
		code, got := rig.doState(c.method, c.path, rig.admin, c.body)
		if code != c.status || c.want != "" && got != c.want+"\n" {
			t.Errorf("%s: %s %s = %d %s, want %d %s", name, c.method, c.path, code, got, c.status, c.want)
		}
	}
	if read, err := rig.st.TenantByID(context.Background(), 2); err != nil || read.Disabled != nil {
		t.Fatalf("after the refusals tenant 2 = %+v %v, want enabled", read, err)
	}
	if read, err := rig.st.TenantByID(context.Background(), store.DefaultTenantID); err != nil || read.Disabled != nil {
		t.Fatalf("the default tenant = %+v %v, want enabled", read, err)
	}
}

// Only a platform administrator disables or enables a tenant: a member of
// the default tenant lacks the level, another tenant's administrator is
// outside the action's platform scope (and cannot enable its own tenant),
// and an anonymous caller is not signed in.
func TestTenantStateRoutesAreAPlatformAdministratorsOnly(t *testing.T) {
	rig := newTenantsRig(t)
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/tenants/2/disable", `{"reason":"admin"}`},
		{http.MethodPost, "/api/v1/tenants/2/enable", ""},
	} {
		for _, c := range []struct {
			who    string
			cookie *http.Cookie
			status int
			want   string
		}{
			{"a member", rig.member, http.StatusForbidden, `{"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}`},
			{"the tenant's own administrator", rig.other, http.StatusForbidden,
				`{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"tenants.manage"}}`},
			{"an anonymous caller", &http.Cookie{Name: "unrelated", Value: "x"}, http.StatusUnauthorized, ""},
		} {
			code, got := rig.do(r.method, r.path, c.cookie, r.body)
			if code != c.status || c.want != "" && got != c.want+"\n" {
				t.Errorf("%s: %s %s = %d %s, want %d %s", c.who, r.method, r.path, code, got, c.status, c.want)
			}
		}
	}
	if read, err := rig.st.TenantByID(context.Background(), 2); err != nil || read.Disabled != nil {
		t.Fatalf("tenant 2 = %+v %v, want enabled", read, err)
	}
}

// Disabling a tenant ends its sessions at once and refuses its password
// sign-in with TENANT_DISABLED, the right password only (a wrong one is
// still invalid credentials), and its platform tokens; the platform's
// sessions are kept. Enabling it lets its administrator sign in again and
// serves the token again.
func TestADisabledTenantsSessionsEndAndItsSignInIsRefused(t *testing.T) {
	rig := newTenantsRig(t)
	boss, err := rig.st.InTenant(2).AuthenticateUser("boss", bossPassword)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := rig.st.InTenant(2).CreatePlatformToken(boss.ID, "boss-ci", store.PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	withToken := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		rig.router.ServeHTTP(rec, req)
		return rec
	}
	if rec := withToken(); rec.Code != http.StatusOK {
		t.Fatalf("the platform token before = %d %s", rec.Code, rec.Body)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/auth/me", rig.other, ""); code != http.StatusOK {
		t.Fatalf("the tenant's administrator before = %d %s", code, got)
	}
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants/2/disable", rig.admin, `{"reason":"security"}`); code != http.StatusOK {
		t.Fatalf("disable = %d %s", code, got)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/auth/me", rig.other, ""); code != http.StatusUnauthorized {
		t.Fatalf("the tenant's session after the disable = %d %s, want 401", code, got)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/auth/me", rig.admin, ""); code != http.StatusOK {
		t.Fatalf("the platform's session after the disable = %d %s", code, got)
	}
	rec := loginFrom(rig, "198.51.100.30", `{"username":"boss","password":"`+bossPassword+`","tenant":"second"}`)
	if rec.Code != http.StatusForbidden || rec.Body.String() != tenantDisabledJSON+"\n" {
		t.Fatalf("sign-in of a disabled tenant = %d %s", rec.Code, rec.Body)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == managementCookie && c.Value != "" {
			t.Fatal("a refused sign-in set a session")
		}
	}
	if rec := withToken(); rec.Code != http.StatusForbidden || rec.Body.String() != tenantDisabledJSON+"\n" {
		t.Fatalf("the platform token after the disable = %d %s", rec.Code, rec.Body)
	}
	rec = loginFrom(rig, "198.51.100.31", `{"username":"boss","password":"wrong-password-2026","tenant":"second"}`)
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != invalidCredentials {
		t.Fatalf("a wrong password in a disabled tenant = %d %s", rec.Code, rec.Body)
	}
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants/2/enable", rig.admin, ""); code != http.StatusOK {
		t.Fatalf("enable = %d %s", code, got)
	}
	rec = loginFrom(rig, "198.51.100.32", `{"username":"boss","password":"`+bossPassword+`","tenant":"second"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("sign-in after the enable = %d %s", rec.Code, rec.Body)
	}
	if rec := withToken(); rec.Code != http.StatusOK {
		t.Fatalf("the platform token after the enable = %d %s", rec.Code, rec.Body)
	}
}

// Disabling takes access away, so a limited server still serves it;
// enabling gives access back, so a read-only or locked server refuses it as
// a change and does not offer it, while a limit that refuses only growth
// serves it (a tenant holds nothing).
func TestALimitedPlatformServesTenantStateDisablesOnly(t *testing.T) {
	rig := newTenantsRig(t)
	for _, c := range []struct {
		access featuregate.Access
		code   string
		text   string
	}{
		{featuregate.ReadOnly, messages.ErrorPlatformReadOnly, "this server is read-only; what runs keeps running and can be viewed, changes are refused"},
		{featuregate.Locked, messages.ErrorPlatformLocked, "this server is locked; it can be viewed, and changes and inference are refused until it is unlocked"},
	} {
		rig.limiter.set(PlatformLimit{Access: c.access})
		frozen := strings.NewReplacer(`"can_rename":true`, `"can_rename":false`, `"can_enable":true`, `"can_enable":false`).Replace(secondDisabledJSON)
		code, got := rig.doState(http.MethodPost, "/api/v1/tenants/2/disable", rig.admin, `{"reason":"policy"}`)
		if code != http.StatusOK || got != frozen+"\n" {
			t.Fatalf("disable under %v = %d %s, want %s", c.access, code, got, frozen)
		}
		code, got = rig.do(http.MethodPost, "/api/v1/tenants/2/enable", rig.admin, "")
		if code != http.StatusForbidden || got != `{"code":"`+c.code+`","error":"`+c.text+`"}`+"\n" {
			t.Fatalf("enable under %v = %d %s", c.access, code, got)
		}
		if read, err := rig.st.TenantByID(context.Background(), 2); err != nil || read.Disabled == nil {
			t.Fatalf("tenant 2 under %v = %+v %v, want still disabled", c.access, read, err)
		}
	}
	rig.limiter.set(PlatformLimit{Access: featuregate.Full, Growth: messages.NewProductError("ACME_GROWTH_HELD", "no growth", nil)})
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants/2/enable", rig.admin, ""); code != http.StatusOK || got != secondTenantJSON+"\n" {
		t.Fatalf("enable under a growth limit = %d %s", code, got)
	}
}

// A caller whose credential was checked before this process read another
// process's disable (the minute of ADR 0100 decision 7) still starts no new
// work: the store reads the tenant's row in the write, and each route
// answers 409 TENANT_DISABLED and writes nothing. Reducing writes are served.
func TestADisabledTenantsNewWorkIsRefusedAtEachRoute(t *testing.T) {
	h, st, _, theirs, carol := tenantFixture(t)
	member := auth.Claims{UserID: carol.ID, Username: "carol", Role: "user", TenantID: 2}
	stopped, err := createDeployment(st, &store.Deployment{TenantID: 2, OwnerAccountID: carol.ID, Name: "idle", ServedName: "idle", Replicas: 1, State: store.DeployStopped})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.LoadTenantStates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`UPDATE tenants SET disabled_at = ?, disable_reason = ? WHERE id = 2`, time.Now().UTC(), store.LockReasonAdmin).Error; err != nil {
		t.Fatal(err)
	}
	if st.TenantRefusal(2) != nil {
		t.Fatal("the snapshot already saw the disable; the test proves nothing")
	}
	call := func(handler http.HandlerFunc, method string, id uint, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler(rec, as(withID(httptest.NewRequest(method, "/api/v1/deployments/x", strings.NewReader(body)), id), member))
		return rec
	}
	for name, c := range map[string]struct {
		handler      http.HandlerFunc
		method, body string
		id           uint
	}{
		"clone":         {h.cloneDeployment, http.MethodPost, `{"name":"copy"}`, theirs.ID},
		"start":         {h.startDeployment, http.MethodPost, "", stopped.ID},
		"more replicas": {h.scaleReplicas, http.MethodPut, `{"replicas":3}`, theirs.ID},
	} {
		if rec := call(c.handler, c.method, c.id, c.body); rec.Code != http.StatusConflict || rec.Body.String() != tenantDisabledJSON+"\n" {
			t.Errorf("%s = %d %s, want 409 %s", name, rec.Code, rec.Body, tenantDisabledJSON)
		}
	}
	deps, err := st.InTenant(2).ListDeployments()
	if err != nil || len(deps) != 2 {
		t.Fatalf("tenant 2's deployments = %d %v, want the two from before", len(deps), err)
	}
	for _, dep := range deps {
		if dep.ID == stopped.ID && dep.State != store.DeployStopped || dep.ID == theirs.ID && dep.Replicas != theirs.Replicas {
			t.Fatalf("deployment %d = %+v, want it unchanged", dep.ID, dep)
		}
	}
	if rec := call(h.stopDeployment, http.MethodPost, theirs.ID, ""); rec.Code != http.StatusOK {
		t.Fatalf("stop = %d %s, want it served", rec.Code, rec.Body)
	}
}

// A wake of a disabled tenant's sleeping replica is new work: the route
// answers 409 TENANT_DISABLED and the replica stays asleep.
func TestADisabledTenantsWakeIsRefused(t *testing.T) {
	f := newSleepFixture(t)
	if err := f.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	carol, _, err := f.st.InTenant(2).CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	dep := f.deployment(t, &store.Deployment{TenantID: 2, OwnerAccountID: carol.ID, Name: "dozer", ServedName: "dozer", Engine: "vllm", Sleepable: true, DesiredSleep: 1})
	f.instance(t, dep, "dozer-1", 1)
	if _, err := f.st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/x/wake", nil)
	req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": jsonOfUint(dep.ID)}))
	f.h.wakeDeployment(rec, as(req, auth.Claims{UserID: carol.ID, Username: "carol", Role: "user", TenantID: 2}))
	if rec.Code != http.StatusConflict || rec.Body.String() != tenantDisabledJSON+"\n" {
		t.Fatalf("wake = %d %s, want 409 %s", rec.Code, rec.Body, tenantDisabledJSON)
	}
	inst, err := f.st.InstanceByUUID("dozer-1")
	if err != nil || inst.SleepLevel != 1 || strings.Contains(inst.DesiredStateJSON, `"desired_sleep":0`) {
		t.Fatalf("the replica = %+v %v, want it still asleep", inst, err)
	}
}
