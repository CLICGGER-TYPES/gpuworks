package extmodule

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// settledTenantList is the tenant list's create answer once the server has
// read its pushed state back: a server that has just started answers
// TENANT_CAPACITY_NOT_READ until then.
func settledTenantList(t *testing.T, e *testenv.Env) (canCreate bool, refusal map[string]any, total int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		canCreate, refusal, total = tenantListState(t, e)
		if refusal == nil || refusal["code"] != "TENANT_CAPACITY_NOT_READ" {
			return canCreate, refusal, total
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tenant capacity is still not read: %v", refusal)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// tenantsOffered is the console manifest's tenants_available for the
// administrator, false when the field is absent; it fails the test when
// tenant_shown, which names the administrator's tenant in the account menu,
// says otherwise (ADR 0136 decision 11.10).
func tenantsOffered(t *testing.T, e *testenv.Env) bool {
	t.Helper()
	status, body := send(t, e.API(t), http.MethodGet, "/api/v1/console/manifest", "")
	if status != http.StatusOK {
		t.Fatalf("console manifest = %d %s", status, body)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	raw, ok := out["tenants_available"]
	if ok && string(raw) != "true" {
		t.Fatalf("tenants_available = %s, want true or absent", raw)
	}
	if shown, has := out["tenant_shown"]; has != ok || (has && string(shown) != "true") {
		t.Fatalf("tenant_shown = %s (present %v) beside tenants_available %v: %s", shown, has, ok, body)
	}
	return ok
}

// Without an extension that sets a tenant capacity the core keeps the
// installation to its default tenant (ADR 0136 decision 11.4, amended
// 2026-12-13): a server with no module refuses a second tenant 409
// TENANT_CAPACITY_NOT_SET, does not offer the tenants page and does not
// name the tenant in the account menu; so does a
// server whose module has pushed nothing yet. The module's pushed 1 refuses
// with its own code and a pushed null lets a tenant in. A restart with the
// module reads its null back; a restart without it is back to the core's
// default, which keeps the tenant made meanwhile and still offers the page
// for it. On real servers over one data directory.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestWithoutATenantCapacityOnlyTheDefaultTenantIsAllowed -v
func TestWithoutATenantCapacityOnlyTheDefaultTenantIsAllowed(t *testing.T) {
	dir := t.TempDir()
	boot := func(t *testing.T, mods ...app.Module) *testenv.Env {
		return testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
			cfg.DataDir, cfg.DBPath, cfg.Extensions = dir, filepath.Join(dir, "gpuworks.db"), app.Extensions{Modules: mods}
		})
	}
	refusedByTheCore := func(t *testing.T, e *testenv.Env, wantTotal int) {
		t.Helper()
		if can, refusal, total := settledTenantList(t, e); can || refusal["code"] != "TENANT_CAPACITY_NOT_SET" || total != wantTotal {
			t.Fatalf("the list: can_create %v, refusal %v, total %d", can, refusal, total)
		}
		status, body := send(t, e.API(t), http.MethodPost, "/api/v1/tenants", `{"slug":"beta","name":"Beta","admin":{"username":"chief"}}`)
		if code, params := productError(body); status != http.StatusConflict || code != "TENANT_CAPACITY_NOT_SET" || len(params) != 0 {
			t.Fatalf("a new tenant = %d %s", status, body)
		}
		if _, _, total := tenantListState(t, e); total != wantTotal {
			t.Fatalf("a refused creation left %d tenants, want %d", total, wantTotal)
		}
	}

	t.Run("no module", func(t *testing.T) {
		e := boot(t)
		refusedByTheCore(t, e, 1)
		if tenantsOffered(t, e) {
			t.Fatal("the tenants page is offered with only the default tenant and none allowed")
		}
	})
	t.Run("a module that has pushed nothing", func(t *testing.T) {
		mod := &capacityModule{}
		e := boot(t, mod)
		refusedByTheCore(t, e, 1)
		mod.push(t, `{"max_tenants":1,"refuse":{"code":"CAPMOD_TENANTS_FULL"}}`)
		status, body := send(t, e.API(t), http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":"Acme"}`)
		if code, _ := productError(body); status != http.StatusConflict || code != "CAPMOD_TENANTS_FULL" {
			t.Fatalf("under the module's 1 = %d %s", status, body)
		}
		if tenantsOffered(t, e) {
			t.Fatal("the tenants page is offered under a capacity of 1 with only the default tenant")
		}
		mod.push(t, `{"max_tenants":null,"refuse":{"code":"CAPMOD_TENANTS_FULL"}}`)
		if !tenantsOffered(t, e) {
			t.Fatal("the tenants page is not offered while a tenant can be created")
		}
		if status, body := send(t, e.API(t), http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":"Acme"}`); status != http.StatusCreated {
			t.Fatalf("under the module's null = %d %s", status, body)
		}
	})
	t.Run("the module restarted", func(t *testing.T) {
		e := boot(t, &capacityModule{})
		if can, refusal, total := settledTenantList(t, e); !can || refusal != nil || total != 2 {
			t.Fatalf("after the restart: can_create %v, refusal %v, total %d", can, refusal, total)
		}
	})
	t.Run("the module gone", func(t *testing.T) {
		e := boot(t)
		refusedByTheCore(t, e, 2)
		if status, body := send(t, e.API(t), http.MethodGet, "/api/v1/tenants/2", ""); status != http.StatusOK {
			t.Fatalf("the tenant made under the module = %d %s", status, body)
		}
		if !tenantsOffered(t, e) {
			t.Fatal("the tenants page is not offered though a tenant besides the default exists")
		}
	})
}
