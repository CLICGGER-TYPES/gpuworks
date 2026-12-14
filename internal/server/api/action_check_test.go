package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// requestAs is a request whose identity managementAuth resolved as claims.
func requestAs(method string, claims auth.Claims) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/x", nil)
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: claims}))
}

func refusalOf(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var body struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	return body.Code, body.Params
}

// A route's check answers each caller of ADR 0101 decision 3 by the role
// ceiling. A missing level keeps today's ADMINISTRATOR_REQUIRED; an action
// outside another tenant's scope, or not yet on the tenant allowlist (ADR
// 0136, auth.OpenToTenants), is ACTION_NOT_ALLOWED naming the action.
// No request reaches a non-default tenant yet (a session of another
// tenant's account is not found until ADR 0094 step 3), so the identity is
// given here as managementAuth would give it.
func TestRouteCheckAnswersEveryCallerByTheCeiling(t *testing.T) {
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, tc := range []struct {
		caller string
		claims auth.Claims
		act    auth.Action
		status int
		code   string
	}{
		{"platform administrator", auth.Claims{Role: "admin", TenantID: auth.DefaultTenantID}, auth.ActionNodesTerminal, http.StatusNoContent, ""},
		{"default member, platform member's action", auth.Claims{Role: "user", TenantID: auth.DefaultTenantID}, auth.ActionNodesUpdate, http.StatusNoContent, ""},
		{"default member, administrator's action", auth.Claims{Role: "user", TenantID: auth.DefaultTenantID}, auth.ActionNodesTerminal, http.StatusForbidden, ErrorAdministratorRequired},
		{"tenant administrator, tenant action", auth.Claims{Role: "admin", TenantID: 2}, auth.ActionUsersManage, http.StatusNoContent, ""},
		{"tenant administrator, catalog read on the allowlist", auth.Claims{Role: "admin", TenantID: 2}, auth.ActionModelsRead, http.StatusNoContent, ""},
		{"tenant administrator, platform action", auth.Claims{Role: "admin", TenantID: 2}, auth.ActionNodesRead, http.StatusForbidden, ErrorActionNotAllowed},
		{"tenant member, tenant member's action", auth.Claims{Role: "user", TenantID: 2}, auth.ActionDeploymentsCreate, http.StatusNoContent, ""},
		{"tenant member, tenant administrator's action", auth.Claims{Role: "user", TenantID: 2}, auth.ActionUsersRead, http.StatusForbidden, ErrorAdministratorRequired},
		{"tenant member, platform administrator's action", auth.Claims{Role: "user", TenantID: 2}, auth.ActionServerUpgrade, http.StatusForbidden, ErrorActionNotAllowed},
	} {
		rec := httptest.NewRecorder()
		actionGuard(tc.act, served).ServeHTTP(rec, requestAs(http.MethodGet, tc.claims))
		if rec.Code != tc.status {
			t.Errorf("%s, %s: %d %s, want %d", tc.caller, tc.act, rec.Code, rec.Body, tc.status)
			continue
		}
		if tc.code == "" {
			continue
		}
		code, params := refusalOf(t, rec)
		if code != tc.code {
			t.Errorf("%s, %s: code %s, want %s", tc.caller, tc.act, code, tc.code)
		}
		if tc.code == ErrorActionNotAllowed && (len(params) != 1 || params["action"] != tc.act.Name()) {
			t.Errorf("%s, %s: params %v, want the action alone", tc.caller, tc.act, params)
		}
	}
}

// Without the identity managementAuth resolves, a route's check lets
// nothing through.
func TestRouteCheckWithoutAnIdentityIsUnauthenticated(t *testing.T) {
	rec := httptest.NewRecorder()
	actionGuard(auth.ActionDeploymentsRead, http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/deployments", nil))
	if code, _ := refusalOf(t, rec); rec.Code != http.StatusUnauthorized || code != ErrorAuthenticationRequired {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// An extension's refusal names the extension as well as the action.
func TestActionNotAllowedNamesTheExtension(t *testing.T) {
	rec := httptest.NewRecorder()
	refusal := actionNotAllowed("acme.jobs_create", "acme")
	ceilingGuard(auth.ScopePlatform, auth.LevelAdmin, func(*http.Request) error { return refusal }, http.NotFoundHandler()).
		ServeHTTP(rec, requestAs(http.MethodPost, auth.Claims{Role: "admin", TenantID: 2}))
	code, params := refusalOf(t, rec)
	if rec.Code != http.StatusForbidden || code != ErrorActionNotAllowed || params["action"] != "acme.jobs_create" || params["extension"] != "acme" || len(params) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// Letting a request through costs the check no allocation.
func TestRouteCheckAllowsWithoutAllocating(t *testing.T) {
	served := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	guard := actionGuard(auth.ActionDeploymentsCreate, served)
	req := requestAs(http.MethodPost, auth.Claims{Role: "user", TenantID: auth.DefaultTenantID})
	var w http.ResponseWriter = httptest.NewRecorder()
	if n := testing.AllocsPerRun(100, func() { guard.ServeHTTP(w, req) }); n != 0 {
		t.Fatalf("the allowed path allocates %v times", n)
	}
}

// A route on neither list is refused when the router is built.
func TestARouteWithoutAnActionIsRefusedAtBuild(t *testing.T) {
	defer func() {
		if p := recover(); p == nil || !strings.Contains(p.(string), "GET /api/v1/no-such-route names no action") {
			t.Fatalf("panic %v", p)
		}
	}()
	withRouteAction(http.MethodGet, "/api/v1/no-such-route", http.NotFoundHandler())
}

// batches.read_all: an administrator's console reads every user's batches,
// a member's only their own.
func TestBatchesReadAllIsTheAdministratorsSecondAction(t *testing.T) {
	r := newBatchRig(t)
	for _, tc := range []struct {
		bearer string
		all    bool
	}{{r.session, true}, {r.user, false}} {
		if rec := r.do(tc.bearer, http.MethodGet, "/api/v1/batches", ""); rec.Code != http.StatusOK {
			t.Fatalf("list = %d %s", rec.Code, rec.Body)
		}
		if r.fake.caller.All != tc.all || r.fake.caller.UserID == 0 {
			t.Errorf("caller %+v, want All=%t", r.fake.caller, tc.all)
		}
	}
}

// apikeys.manage_all: an administrator lists and revokes every user's keys;
// a member lists only their own and cannot reach another's.
func TestAPIKeysManageAllIsTheAdministratorsSecondAction(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	member, err := managementSessionTestToken(t, rig.st, rig.signer, auth.Claims{Username: "keys-member", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	for name, bearer := range map[string]string{"admin-key": rig.session, "member-key": member} {
		if rec := rig.do(bearer, http.MethodPost, "/api/v1/apikeys", `{"name":"`+name+`"}`); rec.Code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", name, rec.Code, rec.Body)
		}
	}
	keys, err := rig.st.InTenant(store.DefaultTenantID).ListAPIKeys()
	if err != nil {
		t.Fatal(err)
	}
	created := map[string]string{}
	for _, k := range keys {
		created[k.Name] = k.Prefix
	}
	names := func(bearer string) string {
		rec := rig.do(bearer, http.MethodGet, "/api/v1/apikeys", "")
		var out struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("list = %d %s", rec.Code, rec.Body)
		}
		var got []string
		for _, k := range out.Items {
			if strings.HasSuffix(k.Name, "-key") {
				got = append(got, k.Name)
			}
		}
		return strings.Join(got, ",")
	}
	if got := names(rig.session); !strings.Contains(got, "admin-key") || !strings.Contains(got, "member-key") {
		t.Errorf("administrator lists %q", got)
	}
	if got := names(member); got != "member-key" {
		t.Errorf("member lists %q", got)
	}
	if rec := rig.do(member, http.MethodDelete, "/api/v1/apikeys/"+created["admin-key"], ""); rec.Code != http.StatusNotFound {
		t.Errorf("member revokes the administrator's key = %d %s", rec.Code, rec.Body)
	}
	if rec := rig.do(rig.session, http.MethodDelete, "/api/v1/apikeys/"+created["member-key"], ""); rec.Code != http.StatusOK {
		t.Errorf("administrator revokes the member's key = %d %s", rec.Code, rec.Body)
	}
}

// priority_classes.assign: naming a class when creating a key is an
// administrator's, refused to a member before any key exists.
func TestPriorityClassesAssignIsTheAdministratorsSecondAction(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	member, err := managementSessionTestToken(t, rig.st, rig.signer, auth.Claims{Username: "prio-member", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"name":"prio","priority":{"class":"no-such-class","ceiling":"","policy":"within_ceiling"}}`
	rec := rig.do(member, http.MethodPost, "/api/v1/apikeys", body)
	if code, _ := refusalOf(t, rec); rec.Code != http.StatusForbidden || code != ErrorAdministratorRequired {
		t.Fatalf("member names a class = %d %s", rec.Code, rec.Body)
	}
	if keys, err := rig.st.InTenant(store.DefaultTenantID).ListAPIKeys(); err != nil || len(keys) != 0 {
		t.Fatalf("keys after the refusal: %v %v", keys, err)
	}
	// The administrator passes the check and meets the class's own rule.
	rec = rig.do(rig.session, http.MethodPost, "/api/v1/apikeys", body)
	if code, _ := refusalOf(t, rec); rec.Code == http.StatusForbidden || code == ErrorAdministratorRequired {
		t.Fatalf("administrator names a class = %d %s", rec.Code, rec.Body)
	}
}

// A plugin route's caller is a platform administrator only when the role
// ceiling says so: another tenant's administrator is not one (ADR 0101
// decision 3).
func TestPluginCallerIsAPlatformAdministratorByTheCeiling(t *testing.T) {
	// A route of tenant scope, so another tenant's administrator reaches
	// the plugin and the flag it is sent can be read.
	dyn := newFakeDynamic(t, dynRoute(http.MethodGet, "/who", DynamicMember, func(r *DynamicRoute) { r.Scope = RouteScopeTenant }))
	a := &apiHandlers{d: Deps{Extensions: ExtensionDeps{Dynamic: dyn.ext()}}}
	a.mountDynamic(chi.NewRouter())
	route := &dyn.list()[0]
	for _, tc := range []struct {
		claims auth.Claims
		want   bool
	}{
		{auth.Claims{Role: auth.RoleAdmin, TenantID: auth.DefaultTenantID}, true},
		{auth.Claims{Role: auth.RoleAdmin}, true},
		{auth.Claims{Role: "user", TenantID: auth.DefaultTenantID}, false},
		{auth.Claims{Role: auth.RoleAdmin, TenantID: 2}, false},
	} {
		req := requestAs(http.MethodGet, tc.claims)
		req = req.WithContext(context.WithValue(req.Context(), dynamicRouteKey{}, &matchedRoute{route: route, rest: "/acme_fake/who"}))
		rec := httptest.NewRecorder()
		a.dynamic.serveMatched(rec, req)
		last := dyn.last.Load()
		if rec.Code != http.StatusOK || last == nil || last.caller.PlatformAdmin != tc.want {
			t.Errorf("%+v: %d, caller %+v, want PlatformAdmin=%t", tc.claims, rec.Code, last, tc.want)
		}
	}
}

// The kube list carries the token-bearing apply command only for a caller
// who may manage clusters: the default tenant's administrator, not a member
// and not another tenant's administrator.
func TestKubeApplyCommandFollowsTheCeiling(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/kube/clusters", kubeCreateBody); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	a := &apiHandlers{d: Deps{Store: rig.st}}
	for _, tc := range []struct {
		claims auth.Claims
		want   bool
	}{
		{auth.Claims{Role: auth.RoleAdmin, TenantID: auth.DefaultTenantID}, true},
		{auth.Claims{Role: "user", TenantID: auth.DefaultTenantID}, false},
		{auth.Claims{Role: auth.RoleAdmin, TenantID: 2}, false},
	} {
		rec := httptest.NewRecorder()
		a.listKubeClusters(rec, requestAs(http.MethodGet, tc.claims))
		if got := strings.Contains(rec.Body.String(), `"apply_command"`); rec.Code != http.StatusOK || got != tc.want {
			t.Errorf("%+v: %d apply_command=%t, want %t: %s", tc.claims, rec.Code, got, tc.want, rec.Body)
		}
	}
}
