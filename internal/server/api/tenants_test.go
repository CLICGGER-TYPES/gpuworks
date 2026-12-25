package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenant|TestALimitedPlatform.*Tenant' ./internal/server/api/

// tenantsRig is a router over a file store with the default tenant's
// administrator, a member of the default tenant, and a second tenant
// ("second", id 2) with its own administrator; the tenant capacity, the
// server's limit and the data files' tenancy raise are the test's.
type tenantsRig struct {
	st                   *store.Store
	router               http.Handler
	admin, member, other *http.Cookie
	limiter              *switchLimiter
	capacity             *store.TenantLimit
	raised               []int
	raiseErr             error
}

func newTenantsRig(t *testing.T) *tenantsRig {
	t.Helper()
	return newTenantsRigWith(t, tenantsRigSetup{second: true, pushedState: true})
}

// tenantsRigSetup says what a tenants rig has: the second tenant, and
// pushed state answering the rig's capacity (without it the API holds the
// server to its default tenant, as it does with no pushed state).
type tenantsRigSetup struct{ second, pushedState bool }

func newTenantsRigWith(t *testing.T, setup tenantsRigSetup) *tenantsRig {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "tenants.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("tenants-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rig := &tenantsRig{st: st, limiter: newSwitchLimiter(featuregate.Full)}
	ext := ExtensionDeps{Platform: rig.limiter}
	if setup.pushedState {
		ext.TenantCapacity = func() *store.TenantLimit { return rig.capacity }
	}
	rig.router = Router(Deps{Store: st, Bus: st.Bus, AuthSigner: signer, Server: &raisingServer{rig: rig}, Extensions: ext})
	admin, err := st.UserByID(1)
	if err != nil {
		t.Fatal(err)
	}
	rig.admin = sessionCookie(t, st, admin)
	rig.member = sessionCookie(t, st, createAccount(t, st, store.DefaultTenantID, "member", "user"))
	if setup.second {
		second, err := st.CreateTenant(context.Background(), store.NewTenant{Slug: "second", Name: "Second",
			Admin: &store.NewTenantAdmin{Username: "boss", Password: "second-boss-password-2026"}}, func() *store.TenantLimit { return nil })
		if err != nil {
			t.Fatal(err)
		}
		rig.other = sessionCookie(t, st, second.Admin)
	}
	return rig
}

// raisingServer records the data file raises in its rig, or fails them
// with the rig's error.
type raisingServer struct {
	StaticServerSettings
	rig *tenantsRig
}

func (s *raisingServer) RaiseDataFileTenancy(version int) error {
	if s.rig.raiseErr != nil {
		return s.rig.raiseErr
	}
	s.rig.raised = append(s.rig.raised, version)
	return nil
}

func (rig *tenantsRig) do(method, path string, cookie *http.Cookie, body string) (int, string) {
	rec := tenantRequest(rig.router, method, path, cookie, body)
	return rec.Code, createdAtRE.ReplaceAllString(rec.Body.String(), `"created_at":"T"`)
}

// createdAtRE stands for every tenant's creation time, which the server
// sets.
var createdAtRE = regexp.MustCompile(`"created_at":"[^"]+"`)

// platformRE drops the manifest's platform object, which a limited platform
// adds before the actions.
var platformRE = regexp.MustCompile(`"platform":\{"access":"[a-z_]+","message":\{[^{}]*\}\},`)

func (rig *tenantsRig) tenants(t *testing.T) int64 {
	t.Helper()
	n, err := rig.st.CountTenants(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

const (
	defaultTenantJSON = `{"id":1,"slug":"default","name":"Default","state":"enabled","disable":null,"created_at":"T","sign_in_path":"/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}}`
	secondTenantJSON  = `{"id":2,"slug":"second","name":"Second","state":"enabled","disable":null,"created_at":"T","sign_in_path":"/t/second/login","actions":{"can_rename":true,"can_disable":true,"can_enable":false}}`
	acmeTenantJSON    = `{"id":3,"slug":"acme","name":"Acme","state":"enabled","disable":null,"created_at":"T","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":true,"can_enable":false}}`
)

// A platform administrator lists the tenants, the default tenant first, all
// of them or a page; creates one (201, without and with its first
// administrator, raising this server's data files' tenancy records before
// answering); reads one; and renames one. Everything else about the wire is
// literal: missing ids, methods the routes do not take, and filters the
// list does not take.
func TestTenantRoutesWireJSON(t *testing.T) {
	rig := newTenantsRig(t)
	want := func(method, path, body string, status int, wantBody string) {
		t.Helper()
		code, got := rig.do(method, path, rig.admin, body)
		if code != status || got != wantBody+"\n" {
			t.Fatalf("%s %s = %d %s, want %d %s", method, path, code, got, status, wantBody)
		}
	}
	created := `{"items":[` + defaultTenantJSON + `,` + secondTenantJSON + `],"total":2,"actions":{"can_create":true},"create_refusal":null}`
	want(http.MethodGet, "/api/v1/tenants", "", http.StatusOK, created)

	want(http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":" Acme "}`, http.StatusCreated,
		acmeTenantJSON[:len(acmeTenantJSON)-1]+`,"admin":null}`)
	if len(rig.raised) != 1 || rig.raised[0] != store.TenancyMarkerVersion {
		t.Fatalf("the data files' tenancy records were raised %v, want once to %d", rig.raised, store.TenancyMarkerVersion)
	}

	code, body := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin,
		`{"slug":"beta","name":"Beta","admin":{"username":"chief","password":"beta-chief-password-2026","display_name":"Chief"}}`)
	if code != http.StatusCreated {
		t.Fatalf("creating beta with its administrator = %d %s", code, body)
	}
	var withAdmin struct {
		ID    uint64         `json:"id"`
		Admin map[string]any `json:"admin"`
	}
	if err := json.Unmarshal([]byte(body), &withAdmin); err != nil {
		t.Fatal(err)
	}
	if withAdmin.ID != 4 || withAdmin.Admin["username"] != "chief" || withAdmin.Admin["role"] != auth.RoleAdmin ||
		withAdmin.Admin["display_name"] != "Chief" || len(withAdmin.Admin) != 15 {
		t.Fatalf("beta and its administrator = %s", body)
	}
	assertNoSecret(t, body)
	if u, err := rig.st.InTenant(4).AuthenticateUser("chief", "beta-chief-password-2026"); err != nil || u.Role != auth.RoleAdmin {
		t.Fatalf("chief signing in to beta = %+v, %v", u, err)
	}

	want(http.MethodGet, "/api/v1/tenants?page=2&page_size=2", "", http.StatusOK,
		`{"items":[`+acmeTenantJSON+`,{"id":4,"slug":"beta","name":"Beta","state":"enabled","disable":null,"created_at":"T","sign_in_path":"/t/beta/login","actions":{"can_rename":true,"can_disable":true,"can_enable":false}}],"page":2,"page_size":2,"total":4,"actions":{"can_create":true},"create_refusal":null}`)
	want(http.MethodGet, "/api/v1/tenants/3", "", http.StatusOK, acmeTenantJSON)
	want(http.MethodPatch, "/api/v1/tenants/3", `{"name":"Acme Labs"}`, http.StatusOK,
		`{"id":3,"slug":"acme","name":"Acme Labs","state":"enabled","disable":null,"created_at":"T","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":true,"can_enable":false}}`)

	for name, c := range map[string]struct {
		method, path, body string
		status             int
		want               string
	}{
		"a missing tenant":       {http.MethodGet, "/api/v1/tenants/99", "", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this id","params":{"tenant_id":99}}`},
		"an id that is no id":    {http.MethodGet, "/api/v1/tenants/acme", "", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no resource has this id"}`},
		"renaming a missing one": {http.MethodPatch, "/api/v1/tenants/99", `{"name":"Nobody"}`, http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this id","params":{"tenant_id":99}}`},
		"a rename without a name": {http.MethodPatch, "/api/v1/tenants/3", `{}`, http.StatusBadRequest,
			`{"code":"TENANT_NAME_INVALID","error":"name is required: 1 to 128 characters without control characters","params":{"max":128}}`},
		"a blank rename": {http.MethodPatch, "/api/v1/tenants/3", `{"name":"  "}`, http.StatusBadRequest,
			`{"code":"TENANT_NAME_INVALID","error":"name is required: 1 to 128 characters without control characters","params":{"max":128}}`},
		"a filtered list": {http.MethodGet, "/api/v1/tenants?q=acme", "", http.StatusBadRequest, ""},
		"a bad page":      {http.MethodGet, "/api/v1/tenants?page=0", "", http.StatusBadRequest, ""},
		"deleting":        {http.MethodDelete, "/api/v1/tenants/3", "", http.StatusMethodNotAllowed, ""},
		"replacing":       {http.MethodPut, "/api/v1/tenants", "", http.StatusMethodNotAllowed, ""},
	} {
		code, got := rig.do(c.method, c.path, rig.admin, c.body)
		if code != c.status || c.want != "" && got != c.want+"\n" {
			t.Errorf("%s: %s %s = %d %s, want %d %s", name, c.method, c.path, code, got, c.status, c.want)
		}
	}
	if n := rig.tenants(t); n != 4 {
		t.Fatalf("%d tenants after the refusals, want 4", n)
	}
}

// What a creation is refused with, in the order the rules are checked, and
// that a refused creation creates nothing, not even its administrator, and
// raises no data file.
func TestTenantCreationRefusesBadInputAndCreatesNothing(t *testing.T) {
	rig := newTenantsRig(t)
	const slugInvalid = `{"code":"TENANT_SLUG_INVALID","error":"a slug is 2 to 32 characters of a-z, 0-9 and -, starting with a letter and not ending with -","params":{"max":32,"min":2}}`
	const nameInvalid = `{"code":"TENANT_NAME_INVALID","error":"name is required: 1 to 128 characters without control characters","params":{"max":128}}`
	for name, c := range map[string]struct {
		body   string
		status int
		want   string
	}{
		"no slug":             {`{"name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"an upper-case slug":  {`{"slug":"Acme","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"a slug ending in -":  {`{"slug":"acme-","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"a one-letter slug":   {`{"slug":"a","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"a slug that is long": {`{"slug":"a23456789012345678901234567890123","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"no name":             {`{"slug":"acme"}`, http.StatusBadRequest, nameInvalid},
		"a control character": {`{"slug":"acme","name":"Ac\u0007me"}`, http.StatusBadRequest, nameInvalid},
		"the default slug": {`{"slug":"default","name":"Again"}`, http.StatusConflict,
			`{"code":"TENANT_SLUG_TAKEN","error":"another tenant has this slug","params":{"slug":"default"}}`},
		"a taken slug": {`{"slug":"second","name":"Again"}`, http.StatusConflict,
			`{"code":"TENANT_SLUG_TAKEN","error":"another tenant has this slug","params":{"slug":"second"}}`},
		"an administrator without a username": {`{"slug":"acme","name":"Acme","admin":{"password":"acme-chief-password-2026"}}`, http.StatusBadRequest,
			`{"code":"USERNAME_INVALID","error":"username must be 1 to 64 characters of plain text without surrounding white space","params":{"max":64}}`},
		"an administrator's bad display name": {`{"slug":"acme","name":"Acme","admin":{"username":"chief","display_name":"a\u0000b"}}`, http.StatusBadRequest,
			`{"code":"DISPLAY_NAME_INVALID","error":"display_name is required: text of at most 128 characters without control characters, \"\" to clear it","params":{"max":128}}`},
		"an unknown field": {`{"slug":"acme","name":"Acme","plan":"gold"}`, http.StatusBadRequest, ""},
	} {
		code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, c.body)
		if code != c.status || c.want != "" && got != c.want+"\n" {
			t.Errorf("%s: %d %s, want %d %s", name, code, got, c.status, c.want)
		}
	}
	code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme","admin":{"username":"chief","password":"short"}}`)
	var refusal struct{ Code string }
	if code != http.StatusBadRequest || json.Unmarshal([]byte(got), &refusal) != nil || refusal.Code == "" {
		t.Fatalf("an administrator's weak password = %d %s", code, got)
	}
	if n := rig.tenants(t); n != 2 || len(rig.raised) != 0 {
		t.Fatalf("after the refusals: %d tenants, data files raised %v; want 2 and none", n, rig.raised)
	}
}

// Only a platform administrator reaches the routes: a member of the
// default tenant lacks the level, another tenant's administrator is outside
// the action's platform scope, and an anonymous caller is not signed in.
func TestTenantRoutesAreAPlatformAdministratorsOnly(t *testing.T) {
	rig := newTenantsRig(t)
	for _, r := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/tenants", ""},
		{http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":"Acme"}`},
		{http.MethodGet, "/api/v1/tenants/2", ""},
		{http.MethodPatch, "/api/v1/tenants/2", `{"name":"Taken over"}`},
	} {
		for _, c := range []struct {
			who    string
			cookie *http.Cookie
			status int
			want   string
		}{
			{"a member", rig.member, http.StatusForbidden, `{"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}`},
			{"another tenant's administrator", rig.other, http.StatusForbidden,
				`{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"tenants.manage"}}`},
			{"an anonymous caller", &http.Cookie{Name: "unrelated", Value: "x"}, http.StatusUnauthorized, ""},
		} {
			code, got := rig.do(r.method, r.path, c.cookie, r.body)
			if code != c.status || c.want != "" && got != c.want+"\n" {
				t.Errorf("%s: %s %s = %d %s, want %d %s", c.who, r.method, r.path, code, got, c.status, c.want)
			}
		}
	}
	if n := rig.tenants(t); n != 2 {
		t.Fatalf("%d tenants, want 2", n)
	}
	if read, err := rig.st.TenantByID(context.Background(), 2); err != nil || read.Name != "Second" {
		t.Fatalf("the second tenant reads %+v, %v", read, err)
	}
}

// A creation past the tenant capacity is refused 409 with the capacity's
// own notice, and the list says so before anyone submits: can_create false
// and the same notice. Lowering the capacity under the tenants there are
// touches none of them; without a capacity there is no limit.
func TestTenantCreationIsJudgedAgainstTheTenantCapacity(t *testing.T) {
	rig := newTenantsRig(t)
	full := messages.NewProductError("ACME_TENANTS_FULL", "this server holds at most 3 tenants", map[string]any{"max": 3})
	rig.capacity = &store.TenantLimit{Max: 3, Refuse: full}
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`); code != http.StatusCreated {
		t.Fatalf("the third tenant = %d %s", code, got)
	}
	const refused = `{"code":"ACME_TENANTS_FULL","error":"this server holds at most 3 tenants","params":{"max":3}}`
	code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"beta","name":"Beta","admin":{"username":"chief"}}`)
	if code != http.StatusConflict || got != refused+"\n" {
		t.Fatalf("the fourth tenant = %d %s, want 409 %s", code, got, refused)
	}
	code, got = rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, "")
	const listState = `"actions":{"can_create":false},"create_refusal":{"code":"ACME_TENANTS_FULL","params":{"max":3},"message":"this server holds at most 3 tenants"}}`
	if code != http.StatusOK || got != `{"items":[`+defaultTenantJSON+`],"page":1,"page_size":1,"total":3,`+listState+"\n" {
		t.Fatalf("the list at the capacity = %d %s", code, got)
	}

	rig.capacity = &store.TenantLimit{Max: 1, Refuse: full}
	if n := rig.tenants(t); n != 3 {
		t.Fatalf("a lower capacity left %d tenants, want 3", n)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/tenants/3", rig.admin, ""); code != http.StatusOK {
		t.Fatalf("a tenant above a lowered capacity reads %d %s", code, got)
	}
	rig.capacity = nil
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"beta","name":"Beta"}`); code != http.StatusCreated {
		t.Fatalf("without a capacity = %d %s", code, got)
	}
}

// Under a read-only or locked server, creating and renaming a tenant are
// changes and are refused before the handler, and the list's create
// refusal is that refusal; a limit that refuses only growth serves both,
// since a tenant holds nothing (ADR 0136 decision 11.5).
func TestALimitedPlatformRefusesTenantChanges(t *testing.T) {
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
		for _, r := range []struct{ method, path, body string }{
			{http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":"Acme"}`},
			{http.MethodPatch, "/api/v1/tenants/2", `{"name":"Renamed"}`},
		} {
			code, got := rig.do(r.method, r.path, rig.admin, r.body)
			if code != http.StatusForbidden || got != `{"code":"`+c.code+`","error":"`+c.text+`"}`+"\n" {
				t.Errorf("%s under %v = %d %s", r.method, c.access, code, got)
			}
		}
		// The rename the limit refuses is not offered either.
		frozen := func(tenant string) string {
			return strings.Replace(tenant, `"can_rename":true`, `"can_rename":false`, 1)
		}
		code, got := rig.do(http.MethodGet, "/api/v1/tenants/2", rig.admin, "")
		if code != http.StatusOK || got != frozen(secondTenantJSON)+"\n" {
			t.Fatalf("reading a tenant under %v = %d %s", c.access, code, got)
		}
		code, got = rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, "")
		want := `{"items":[` + frozen(defaultTenantJSON) + `],"page":1,"page_size":1,"total":2,"actions":{"can_create":false},"create_refusal":{"code":"` + c.code + `","message":"` + c.text + `"}}` + "\n"
		if code != http.StatusOK || got != want {
			t.Fatalf("the list under %v = %d %s, want %s", c.access, code, got, want)
		}
	}
	rig.limiter.set(PlatformLimit{Access: featuregate.Full, Growth: messages.NewProductError("ACME_GROWTH_HELD", "no growth", nil)})
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`); code != http.StatusCreated {
		t.Fatalf("a growth limit refused creating a tenant: %d %s", code, got)
	}
	if code, got := rig.do(http.MethodPatch, "/api/v1/tenants/3", rig.admin, `{"name":"Acme Labs"}`); code != http.StatusOK {
		t.Fatalf("a growth limit refused a rename: %d %s", code, got)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, ""); code != http.StatusOK ||
		got != `{"items":[`+defaultTenantJSON+`],"page":1,"page_size":1,"total":3,"actions":{"can_create":true},"create_refusal":null}`+"\n" {
		t.Fatalf("the list under a growth limit = %d %s", code, got)
	}
}

// When this server's data files cannot be raised after the tenant was
// created, the creation answers 500 with the cause: the tenant exists, and
// the next serve open raises the records from the database's marker.
func TestTenantCreationReportsAFailedDataFileRaise(t *testing.T) {
	rig := newTenantsRig(t)
	rig.raiseErr = errors.New("injected tenancy record failure")
	code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("a failed raise = %d %s, want 500", code, got)
	}
	if n := rig.tenants(t); n != 3 {
		t.Fatalf("%d tenants, want the created one kept", n)
	}
}

// Without pushed state, or while no extension's table is in force, the
// server holds itself to its default tenant (ADR 0136 decision 11.4,
// amended 2026-12-13): a creation is refused 409 with the core's own code
// and creates nothing, and the list says so before anyone submits. The
// tenants that exist stay readable and renamable.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestWithoutATenantCapacityOnlyTheDefaultTenantIsAllowed ./internal/server/api/
func TestWithoutATenantCapacityOnlyTheDefaultTenantIsAllowed(t *testing.T) {
	rig := newTenantsRigWith(t, tenantsRigSetup{second: true})
	const refused = `{"code":"TENANT_CAPACITY_NOT_SET","error":"a new tenant cannot be created: no extension sets a tenant capacity"}`
	code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`)
	if code != http.StatusConflict || got != refused+"\n" || rig.tenants(t) != 2 {
		t.Fatalf("a creation without a capacity = %d %s, %d tenants; want 409 %s and 2", code, got, rig.tenants(t), refused)
	}
	code, got = rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, "")
	const listState = `"actions":{"can_create":false},"create_refusal":{"code":"TENANT_CAPACITY_NOT_SET","message":"a new tenant cannot be created: no extension sets a tenant capacity"}}`
	if code != http.StatusOK || got != `{"items":[`+defaultTenantJSON+`],"page":1,"page_size":1,"total":2,`+listState+"\n" {
		t.Fatalf("the list without a capacity = %d %s", code, got)
	}
	if code, got := rig.do(http.MethodPatch, "/api/v1/tenants/2", rig.admin, `{"name":"Second Labs"}`); code != http.StatusOK {
		t.Fatalf("renaming a tenant without a capacity = %d %s", code, got)
	}
}

// A creation refused because the capacity in force is not read yet is a
// refusal before work: the request opened one handler's ledger and sent
// nothing in it (ADR 0147 decision 2).
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTenantCreationBeforeTheCapacityIsReadIsARefusalBeforeWork ./internal/server/api/
func TestTenantCreationBeforeTheCapacityIsReadIsARefusalBeforeWork(t *testing.T) {
	rig := newTenantsRig(t)
	rig.capacity = &store.TenantLimit{Max: 50, NotRead: true,
		Refuse: messages.NewProductError(messages.ErrorTenantCapacityNotRead, messages.TenantCapacityNotReadFallback, nil)}
	watch := watchLedgers(t)
	rec := tenantRequest(rig.router, http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"TENANT_CAPACITY_NOT_READ"`) {
		t.Fatalf("a creation before the capacity is read = %d %s, want 503 TENANT_CAPACITY_NOT_READ", rec.Code, rec.Body)
	}
	expectRefusalBeforeWork(t, watch, "POST /api/v1/tenants", messages.ErrorTenantCapacityNotRead)
}

// While the capacity in force is not read yet, a creation is refused 503
// with the refusal and Retry-After: 1, whatever the tenants are, and
// creates nothing; the list gives the same refusal. Validation still comes
// first.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTenantCreationWaitsForTheCapacityToBeRead ./internal/server/api/
func TestTenantCreationWaitsForTheCapacityToBeRead(t *testing.T) {
	rig := newTenantsRig(t)
	rig.capacity = &store.TenantLimit{Max: 50, NotRead: true,
		Refuse: messages.NewProductError(messages.ErrorTenantCapacityNotRead, messages.TenantCapacityNotReadFallback, nil)}
	const notRead = `{"code":"TENANT_CAPACITY_NOT_READ","error":"the tenant capacity in force is still being read; try again in a moment","retry":true}`
	rec := tenantRequest(rig.router, http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`)
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != notRead+"\n" || rec.Header().Get("Retry-After") != "1" || rig.tenants(t) != 2 {
		t.Fatalf("a creation before the capacity is read = %d %s (Retry-After %q), %d tenants", rec.Code, rec.Body, rec.Header().Get("Retry-After"), rig.tenants(t))
	}
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"A","name":"Acme"}`); code != http.StatusBadRequest || !strings.Contains(got, `"code":"TENANT_SLUG_INVALID"`) {
		t.Fatalf("an invalid slug before the capacity is read = %d %s, want 400", code, got)
	}
	code, got := rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, "")
	const listState = `"actions":{"can_create":false},"create_refusal":{"code":"TENANT_CAPACITY_NOT_READ","message":"the tenant capacity in force is still being read; try again in a moment"}}`
	if code != http.StatusOK || got != `{"items":[`+defaultTenantJSON+`],"page":1,"page_size":1,"total":2,`+listState+"\n" {
		t.Fatalf("the list before the capacity is read = %d %s", code, got)
	}
}

// The console manifest offers the tenants page (tenants_available) to a
// caller that may manage tenants when a tenant can be created now or one
// besides the default tenant exists; a member is never offered it, and an
// installation that can create none and has none is not either. Under the
// same condition every signed-in caller is told to name its tenant
// (tenant_shown), and a caller outside the default tenant always is, without
// reading whether one exists; a tenant once found is not read again.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTheManifestOffersTheTenantsPage ./internal/server/api/
func TestTheManifestOffersTheTenantsPage(t *testing.T) {
	full := messages.NewProductError("ACME_TENANTS_FULL", "full", nil)
	notRead := messages.NewProductError(messages.ErrorTenantCapacityNotRead, messages.TenantCapacityNotReadFallback, nil)
	for _, c := range []struct {
		name     string
		setup    tenantsRigSetup
		capacity *store.TenantLimit
		limit    featuregate.Access
		want     bool
	}{
		{"no pushed state, only the default tenant", tenantsRigSetup{}, nil, featuregate.Full, false},
		{"no pushed state, a second tenant", tenantsRigSetup{second: true}, nil, featuregate.Full, true},
		{"no capacity, only the default tenant", tenantsRigSetup{pushedState: true}, nil, featuregate.Full, true},
		{"room for one more", tenantsRigSetup{pushedState: true}, &store.TenantLimit{Max: 2, Refuse: full}, featuregate.Full, true},
		{"full, only the default tenant", tenantsRigSetup{pushedState: true}, &store.TenantLimit{Max: 1, Refuse: full}, featuregate.Full, false},
		{"full, a second tenant", tenantsRigSetup{second: true, pushedState: true}, &store.TenantLimit{Max: 2, Refuse: full}, featuregate.Full, true},
		{"not read yet, only the default tenant", tenantsRigSetup{pushedState: true}, &store.TenantLimit{NotRead: true, Refuse: notRead}, featuregate.Full, false},
		{"a read-only platform, only the default tenant", tenantsRigSetup{pushedState: true}, nil, featuregate.ReadOnly, false},
		{"a read-only platform, a second tenant", tenantsRigSetup{second: true, pushedState: true}, nil, featuregate.ReadOnly, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newTenantsRigWith(t, c.setup)
			rig.capacity = c.capacity
			rig.limiter.set(PlatformLimit{Access: c.limit})
			code, got := rig.do(http.MethodGet, "/api/v1/console/manifest", rig.admin, "")
			if offered := strings.Contains(got, `"tenants_available":true`); code != http.StatusOK || offered != c.want {
				t.Fatalf("the administrator's manifest = %d %s, want tenants_available %v", code, got, c.want)
			}
			if shown := strings.Contains(got, `"tenant_shown":true`); shown != c.want {
				t.Fatalf("the administrator's manifest = %s, want tenant_shown %v", got, c.want)
			}
			code, got = rig.do(http.MethodGet, "/api/v1/console/manifest", rig.member, "")
			if code != http.StatusOK || strings.Contains(got, "tenants_available") {
				t.Fatalf("a member's manifest = %d %s, want no tenants_available", code, got)
			}
			if shown := strings.Contains(got, `"tenant_shown":true`); shown != c.want {
				t.Fatalf("a member's manifest = %s, want tenant_shown %v", got, c.want)
			}
			if rig.other != nil {
				code, got = rig.do(http.MethodGet, "/api/v1/console/manifest", rig.other, "")
				otherManifest := `{"edition":"community","features":[],"nav":[],"banners":[],"actions":` + tenantAdminActionsJSON(t) + `,"tenant_shown":true}`
				if c.limit != featuregate.Full {
					// A limited platform adds its platform object; the rest is as below.
					got = platformRE.ReplaceAllString(got, "")
				}
				if code != http.StatusOK || got != otherManifest+"\n" {
					t.Fatalf("another tenant's administrator's manifest = %d %s, want %s", code, got, otherManifest)
				}
			}
			// A cookie that is no session: the request is anonymous.
			if code, _ := rig.do(http.MethodGet, "/api/v1/console/manifest", &http.Cookie{Name: "unrelated", Value: "x"}, ""); code != http.StatusUnauthorized {
				t.Fatalf("an anonymous manifest = %d, want 401", code)
			}
		})
	}

	// A failed read of whether another tenant exists offers nothing and
	// leaves the rest of the manifest answering. A caller outside the
	// default tenant is named its tenant without that read (the cases
	// above); with the tenants unreadable its request fails earlier, on the
	// read of its tenant's state, and the refusal names no tenant.
	rig := newTenantsRigWith(t, tenantsRigSetup{second: true})
	if err := rig.st.DB().Exec("ALTER TABLE tenants RENAME TO tenants_away").Error; err != nil {
		t.Fatal(err)
	}
	code, got := rig.do(http.MethodGet, "/api/v1/console/manifest", rig.admin, "")
	if code != http.StatusOK || strings.Contains(got, "tenants_available") || strings.Contains(got, "tenant_shown") || !strings.Contains(got, `"tenants.manage"`) {
		t.Fatalf("the manifest when the tenants cannot be read = %d %s", code, got)
	}
	// The session check failed on a store error that is not a cluster
	// refusal: this server's failure, 500 (ADR 0147 decision 3).
	code, got = rig.do(http.MethodGet, "/api/v1/console/manifest", rig.other, "")
	if code != http.StatusInternalServerError || !strings.HasPrefix(got, `{"code":"INTERNAL_ERROR",`) ||
		strings.Contains(got, "tenant_shown") || strings.Contains(got, `"second"`) || strings.Contains(got, "Second") {
		t.Fatalf("another tenant's manifest when the tenants cannot be read = %d %s, want 500 INTERNAL_ERROR naming no tenant", code, got)
	}

	// Another tenant's caller is named its tenant without reading whether a
	// tenant besides the default exists: that read has not run (and
	// latched) when a later manifest finds the tenants unreadable.
	rig = newTenantsRigWith(t, tenantsRigSetup{second: true})
	if code, got := rig.do(http.MethodGet, "/api/v1/console/manifest", rig.other, ""); code != http.StatusOK || !strings.Contains(got, `"tenant_shown":true`) {
		t.Fatalf("another tenant's manifest = %d %s", code, got)
	}
	if err := rig.st.DB().Exec("ALTER TABLE tenants RENAME TO tenants_away").Error; err != nil {
		t.Fatal(err)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/console/manifest", rig.admin, ""); code != http.StatusOK || strings.Contains(got, "tenant_shown") {
		t.Fatalf("the manifest after another tenant's = %d %s, want no tenant_shown", code, got)
	}

	// Tenants are never deleted: once a manifest has found one besides the
	// default, later manifests do not read again.
	rig = newTenantsRigWith(t, tenantsRigSetup{second: true})
	if code, got := rig.do(http.MethodGet, "/api/v1/console/manifest", rig.member, ""); code != http.StatusOK || !strings.Contains(got, `"tenant_shown":true`) {
		t.Fatalf("a member's manifest = %d %s", code, got)
	}
	if err := rig.st.DB().Exec("ALTER TABLE tenants RENAME TO tenants_away").Error; err != nil {
		t.Fatal(err)
	}
	code, got = rig.do(http.MethodGet, "/api/v1/console/manifest", rig.admin, "")
	if code != http.StatusOK || !strings.Contains(got, `"tenants_available":true`) || !strings.Contains(got, `"tenant_shown":true`) {
		t.Fatalf("the manifest after a tenant was found = %d %s", code, got)
	}
}

// tenantAdminActionsJSON is the manifest's "actions" array of an
// administrator outside the default tenant: the vocabulary's actions within
// that caller's ceiling (the tenant action allowlist), in ordinal order.
func tenantAdminActionsJSON(t *testing.T) string {
	t.Helper()
	caller := auth.Claims{Role: auth.RoleAdmin, TenantID: auth.DefaultTenantID + 1}
	var names []string
	for _, a := range auth.AllActions() {
		if caller.Ceiling(a) == auth.CeilingAllows {
			names = append(names, `"`+a.Name()+`"`)
		}
	}
	got := "[" + strings.Join(names, ",") + "]"
	if !strings.Contains(got, `"users.manage"`) || strings.Contains(got, `"tenants.manage"`) {
		t.Fatalf("a tenant administrator's actions = %s, want users.manage and not tenants.manage", got)
	}
	return got
}
