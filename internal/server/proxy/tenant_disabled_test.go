package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

const tenantDisabledBody = `{"error":{"message":"this tenant is disabled; ask a platform administrator to enable it","type":"permission_error","code":"TENANT_DISABLED","param":null}}` + "\n"

// The key of a disabled tenant's account is refused 403 TENANT_DISABLED
// (ADR 0100 decision 5), the key already checked and cached included, on
// chat and on the model list; only the whole secret learns it, nothing
// reaches an engine, and enabling the tenant serves the key again.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestGatewayRefusesADisabledTenantsKey ./internal/server/proxy/
func TestGatewayRefusesADisabledTenantsKeyWithTenantDisabled(t *testing.T) {
	rig := newKeyScopeRig(t)
	if err := rig.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	owner, err := rig.st.InTenant(2).CreateLocalUser("tess", "", "tenant-two-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	key, err := rig.st.InTenant(2).CreateAPIKey("tess", owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	identify := func(key string) error {
		req := httptest.NewRequest(http.MethodPost, "/v1/batches", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		_, err := rig.p.Identify(req)
		return err
	}
	if err := identify(key); err != nil {
		t.Fatalf("the key before the disable = %v", err)
	}
	if _, err := rig.st.DisableTenant(context.Background(), 2, store.LockReasonPolicy); err != nil {
		t.Fatal(err)
	}
	send := func(handler http.HandlerFunc, method, path, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"chat":   send(rig.p.Handler(), http.MethodPost, "/v1/chat/completions", `{"model":"alpha","messages":[]}`, key),
		"models": send(rig.p.ModelsHandler(), http.MethodGet, "/v1/models", "", key),
	} {
		if rec.Code != http.StatusForbidden || rec.Body.String() != tenantDisabledBody || rec.Header().Get("Retry-After") != "" {
			t.Fatalf("%s with a disabled tenant's key = %d %s, want 403 %s", name, rec.Code, rec.Body, tenantDisabledBody)
		}
	}
	if rec := send(rig.p.Handler(), http.MethodPost, "/v1/chat/completions", `{"model":"alpha","messages":[]}`, key+"x"); rec.Code != http.StatusUnauthorized || rec.Body.String() != invalidAPIKeyBody {
		t.Fatalf("a wrong secret on a disabled tenant's key = %d %s, want 401 %s", rec.Code, rec.Body, invalidAPIKeyBody)
	}
	if err := identify(key); !errors.Is(err, store.ErrTenantDisabled) {
		t.Fatalf("Identify with a disabled tenant's key = %v, want store.ErrTenantDisabled", err)
	}
	if hits := rig.upstreamHits.Load(); hits != 0 {
		t.Fatalf("a disabled tenant's request reached an engine (%d hits)", hits)
	}
	if _, err := rig.st.EnableTenant(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if err := identify(key); err != nil {
		t.Fatalf("the key after the enable = %v", err)
	}
}
