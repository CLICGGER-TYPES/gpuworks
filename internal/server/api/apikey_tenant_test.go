package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestAPIKeyRoutesActInTheCallersTenant|TestOnlyAPlatformAdministratorBindsAKeysPriority|TestKeyUsageRouteAsksForTheCallersTenant' ./internal/server/api/

// keysTenantRig is a router with two tenants, each with an administrator, a
// member and a deployment; every caller is a login session.
type keysTenantRig struct {
	*tokenRig
	member, boss, worker string // the default tenant's member; tenant 2's administrator and member
	mine, theirs         uint   // a deployment of the default tenant and one of tenant 2
}

func newKeysTenantRig(t *testing.T, with ...func(*Deps)) keysTenantRig {
	t.Helper()
	rig := keysTenantRig{tokenRig: newTokenRig(t, with...)}
	t.Cleanup(func() { _ = rig.st.Close() })
	rig.member = tenantSession(t, rig.tokenRig, store.DefaultTenantID, "alice", "user")
	rig.boss = secondTenantSession(t, rig.st, rig.signer, "boss", auth.RoleAdmin)
	rig.worker = secondTenantSession(t, rig.st, rig.signer, "worker", "user")
	var boss store.User
	if err := rig.st.DB().Where("tenant_id = ? AND username = ?", 2, "boss").First(&boss).Error; err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		row  store.Deployment
		into *uint
	}{
		{store.Deployment{TenantID: store.DefaultTenantID, OwnerAccountID: 1, Name: "mine", ServedName: "mine"}, &rig.mine},
		{store.Deployment{TenantID: 2, OwnerAccountID: boss.ID, Name: "theirs", ServedName: "theirs"}, &rig.theirs},
	} {
		dep, err := createDeployment(rig.st, &d.row)
		if err != nil {
			t.Fatal(err)
		}
		*d.into = dep.ID
	}
	return rig
}

// createKey makes a key as bearer and answers its prefix and the whole key.
func (rig keysTenantRig) createKey(t *testing.T, bearer, body string) (prefix, full string) {
	t.Helper()
	rec := rig.do(bearer, http.MethodPost, "/api/v1/apikeys", body)
	var out map[string]string
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out["key"] == "" {
		t.Fatalf("create %s = %d %s", body, rec.Code, rec.Body)
	}
	return auth.PrefixOf(out["key"]), out["key"]
}

// keyNames is the sorted names of the keys bearer lists.
func (rig keysTenantRig) keyNames(t *testing.T, bearer string) []string {
	t.Helper()
	rec := rig.do(bearer, http.MethodGet, "/api/v1/apikeys", "")
	var page struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Total != len(page.Items) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	names := []string{}
	for _, k := range page.Items {
		names = append(names, k.Name)
	}
	slices.Sort(names)
	return names
}

func wantKeyAnswer(t *testing.T, what string, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != body {
		t.Errorf("%s = %d %s, want %d %s", what, rec.Code, rec.Body, status, body)
	}
}

// The API key routes act in the caller's tenant (ADR 0101 decisions 3 and
// 8): a tenant's member makes, scopes and revokes its own keys, its
// administrator every key of the tenant, and neither tenant's callers,
// administrators included, list, scope or revoke a key of the other, nor
// grant a deployment of the other, which answers as one that does not
// exist.
func TestAPIKeyRoutesActInTheCallersTenant(t *testing.T) {
	rig := newKeysTenantRig(t)
	const missing = `{"code":"API_KEY_NOT_FOUND","error":"no live API key has this prefix"}`

	adminKey, _ := rig.createKey(t, rig.session, `{"name":"admin-key"}`)
	aliceKey, _ := rig.createKey(t, rig.member, `{"name":"alice-key"}`)
	bossKey, _ := rig.createKey(t, rig.boss, `{"name":"boss-key"}`)
	workerKey, workerFull := rig.createKey(t, rig.worker, fmt.Sprintf(`{"name":"worker-key","all_deployments":false,"deployment_ids":[%d]}`, rig.theirs))

	identity, err := rig.st.ResolveAPIKey(workerFull)
	if err != nil || identity.TenantID != 2 || !identity.Restricted || !identity.Allows(rig.theirs) || identity.Allows(rig.mine) {
		t.Fatalf("the worker's key resolves to %+v (%v), want tenant 2 and only its deployment", identity, err)
	}

	for _, c := range []struct {
		who, bearer string
		want        []string
	}{
		{"the platform administrator", rig.session, []string{"admin-key", "alice-key"}},
		{"the default tenant's member", rig.member, []string{"alice-key"}},
		{"tenant 2's administrator", rig.boss, []string{"boss-key", "worker-key"}},
		{"tenant 2's member", rig.worker, []string{"worker-key"}},
	} {
		if got := rig.keyNames(t, c.bearer); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s lists %v, want %v", c.who, got, c.want)
		}
	}
	if rec := rig.do(rig.worker, http.MethodGet, "/api/v1/apikeys", ""); !strings.Contains(rec.Body.String(),
		fmt.Sprintf(`"all_deployments":false,"deployments":[{"id":%d,"name":"theirs","served_name":"theirs"}]`, rig.theirs)) {
		t.Errorf("the worker's key names its deployment: %s", rec.Body)
	}

	// Another tenant's deployment is as unknown as one that never existed.
	for _, id := range []uint{rig.mine, 987654} {
		unknown := fmt.Sprintf(`{"code":"API_KEY_DEPLOYMENT_UNKNOWN","error":"unknown deployments [%d]","params":{"ids":[%d]}}`, id, id)
		scope := fmt.Sprintf(`"all_deployments":false,"deployment_ids":[%d]`, id)
		wantKeyAnswer(t, "tenant 2 creates a key for another tenant's deployment",
			rig.do(rig.boss, http.MethodPost, "/api/v1/apikeys", `{"name":"reach",`+scope+`}`), http.StatusBadRequest, unknown)
		wantKeyAnswer(t, "tenant 2 scopes its key to another tenant's deployment",
			rig.do(rig.worker, http.MethodPut, "/api/v1/apikeys/"+workerKey+"/scope", `{`+scope+`}`), http.StatusBadRequest, unknown)
	}

	// Neither tenant reaches the other's keys, nor a member another
	// member's of its own tenant.
	for _, c := range []struct{ who, bearer, prefix string }{
		{"tenant 2's administrator on the default tenant's key", rig.boss, adminKey},
		{"tenant 2's administrator on the default member's key", rig.boss, aliceKey},
		{"tenant 2's member on the default tenant's key", rig.worker, aliceKey},
		{"tenant 2's member on its administrator's key", rig.worker, bossKey},
		{"the platform administrator on tenant 2's key", rig.session, workerKey},
		{"the default tenant's member on tenant 2's key", rig.member, bossKey},
	} {
		wantKeyAnswer(t, c.who+": scope", rig.do(c.bearer, http.MethodPut, "/api/v1/apikeys/"+c.prefix+"/scope", `{"all_deployments":true}`), http.StatusNotFound, missing)
		if rec := rig.do(c.bearer, http.MethodDelete, "/api/v1/apikeys/"+c.prefix, ""); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"code":"API_KEY_NOT_FOUND"`) {
			t.Errorf("%s: revoke = %d %s, want 404 API_KEY_NOT_FOUND", c.who, rec.Code, rec.Body)
		}
	}
	if again, err := rig.st.ResolveAPIKey(workerFull); err != nil || !again.Restricted || len(again.Deployments) != 1 {
		t.Fatalf("the worker's key after the refused calls = %+v (%v), want it unchanged", again, err)
	}

	// Within the tenant the member changes its own key and the
	// administrator any key.
	if rec := rig.do(rig.worker, http.MethodPut, "/api/v1/apikeys/"+workerKey+"/scope", `{"all_deployments":true}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"all_deployments":true,"deployments":[]`) {
		t.Errorf("the worker widens its key = %d %s", rec.Code, rec.Body)
	}
	wantKeyAnswer(t, "tenant 2's administrator revokes the member's key",
		rig.do(rig.boss, http.MethodDelete, "/api/v1/apikeys/"+workerKey, ""), http.StatusOK, `{"status":"revoked"}`)
	if _, err := rig.st.ResolveAPIKey(workerFull); err == nil {
		t.Error("the revoked key still authenticates")
	}
}

// Request priority classes are the platform's (priority_classes.assign, ADR
// 0101 decision 1), so a tenant's administrator may not bind its own key to
// one, when creating it or later, and the answer is the same whether the
// class exists. The console manifest says so, by which the console hides
// the control: it lists the key actions and not that one.
func TestOnlyAPlatformAdministratorBindsAKeysPriority(t *testing.T) {
	rig := newKeysTenantRig(t)
	if err := rig.st.CreatePriorityClass(store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), &store.PriorityClass{Name: "acme-high", Value: 90}); err != nil {
		t.Fatal(err)
	}
	prefix, _ := rig.createKey(t, rig.boss, `{"name":"boss-key"}`)
	for _, class := range []string{"acme-high", "no-such-class", ""} {
		binding := `{"class":"` + class + `","ceiling":"","policy":"fixed"}`
		for what, rec := range map[string]*httptest.ResponseRecorder{
			"create": rig.do(rig.boss, http.MethodPost, "/api/v1/apikeys", `{"name":"bound","priority":`+binding+`}`),
			"bind":   rig.do(rig.boss, http.MethodPut, "/api/v1/apikeys/"+prefix+"/priority", binding),
		} {
			code, params := refusalOf(t, rec)
			if rec.Code != http.StatusForbidden || code != ErrorActionNotAllowed || params["action"] != "priority_classes.assign" || strings.Contains(rec.Body.String(), "acme-high") {
				t.Errorf("tenant 2's administrator %ss class %q = %d %s, want 403 %s", what, class, rec.Code, rec.Body, ErrorActionNotAllowed)
			}
		}
	}
	if got := rig.keyNames(t, rig.boss); !reflect.DeepEqual(got, []string{"boss-key"}) {
		t.Errorf("keys after the refused creates = %v", got)
	}
	if rec := rig.do(rig.boss, http.MethodGet, "/api/v1/apikeys", ""); !strings.Contains(rec.Body.String(), `"priority":{"class":"","ceiling":"","policy":"within_ceiling"}`) {
		t.Errorf("the key's binding after the refusals: %s", rec.Body)
	}

	keyActions := []string{"apikeys.read", "apikeys.manage", "apikeys.manage_all", "usage.read_keys", "priority_classes.read", "priority_classes.assign"}
	for _, c := range []struct {
		who, bearer string
		want        []string
	}{
		{"the platform administrator", rig.session, keyActions},
		{"tenant 2's administrator", rig.boss, []string{"apikeys.read", "apikeys.manage", "apikeys.manage_all", "usage.read_keys"}},
		{"tenant 2's member", rig.worker, []string{"apikeys.read", "apikeys.manage", "usage.read_keys"}},
	} {
		rec := rig.do(c.bearer, http.MethodGet, "/api/v1/console/manifest", "")
		var manifest struct {
			Actions []string `json:"actions"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &manifest) != nil {
			t.Fatalf("%s: manifest = %d %s", c.who, rec.Code, rec.Body)
		}
		got := []string{}
		for _, a := range keyActions {
			if slices.Contains(manifest.Actions, a) {
				got = append(got, a)
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: the manifest lists %v of the key actions, want %v", c.who, got, c.want)
		}
	}
}

// GET /analytics/key-usage asks for the caller's tenant and no other (ADR
// 0101 decision 10), whatever the request says; what the service answers
// for a tenant is analytics.TestKeyUsageIsTheCallersTenant's.
func TestKeyUsageRouteAsksForTheCallersTenant(t *testing.T) {
	fake := &fakeAnalytics{}
	rig := newKeysTenantRig(t, func(d *Deps) { d.Analytics = fake })
	for _, bearer := range []string{rig.session, rig.member, rig.boss, rig.worker} {
		if rec := rig.do(bearer, http.MethodGet, "/api/v1/analytics/key-usage?tenant_id=1", ""); rec.Code != http.StatusOK {
			t.Fatalf("key usage = %d %s", rec.Code, rec.Body)
		}
	}
	if want := []store.TenantID{1, 1, 2, 2}; !reflect.DeepEqual(fake.keyTenants, want) {
		t.Errorf("the route asked for tenants %v, want %v", fake.keyTenants, want)
	}
}
