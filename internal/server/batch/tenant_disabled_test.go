package batch

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// The key of a disabled tenant's account is answered 403 tenant_disabled on
// every route, without Retry-After: the key is fine, the tenant behind it is
// not (ADR 0100 decision 5). The handler is not reached.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestV1RoutesAnswerADisabledTenantsKey|TestADisabledTenantCreatesNoBatch' ./internal/server/batch/
func TestV1RoutesAnswerADisabledTenantsKeyWith403(t *testing.T) {
	r := newRig(t, Config{}, echo)
	r.start()
	v := &v1Rig{rig: r, h: r.svc.V1Handler(func(*http.Request) (Owner, auth.Claims, error) { return Owner{}, auth.Claims{}, ErrTenantDisabled })}
	for _, route := range V1Routes {
		parts := strings.SplitN(route, " ", 2)
		path := strings.ReplaceAll(parts[1], "{id}", "file-000000000000000000000000")
		rec := v.do("k1", parts[0], path, "", nil)
		if rec.Code != 403 || rec.Header().Get("Retry-After") != "" {
			t.Errorf("%s with a disabled tenant's key = %d Retry-After=%q, want 403 without Retry-After", route, rec.Code, rec.Header().Get("Retry-After"))
		}
		if got := rec.Body.String(); got != `{"error":{"message":"this tenant is disabled; ask a platform administrator to enable it","type":"permission_error","param":null,"code":"tenant_disabled"}}`+"\n" {
			t.Errorf("%s 403 body = %s", route, got)
		}
	}
}

// A batch the store refuses because its tenant was disabled after the key
// was checked is answered 409 tenant_disabled and nothing is sent; the
// batches admitted before keep running (only the creation is refused).
func TestADisabledTenantCreatesNoBatch(t *testing.T) {
	v := newV1Rig(t)
	file := v.uploadBatchFile("k1", inputLines(1))["id"].(string)
	before := len(v.repo.batches)
	v.repo.mu.Lock()
	v.repo.createErr = ErrTenantDisabled
	v.repo.mu.Unlock()
	rec := v.do("k1", "POST", "/v1/batches", "application/json", strings.NewReader(fmt.Sprintf(`{"input_file_id":%q,"endpoint":"/v1/chat/completions","completion_window":"24h"}`, file)))
	if rec.Code != 409 || rec.Body.String() != `{"error":{"message":"this tenant is disabled; ask a platform administrator to enable it","type":"invalid_request_error","param":null,"code":"tenant_disabled"}}`+"\n" {
		t.Fatalf("create in a disabled tenant = %d %s", rec.Code, rec.Body)
	}
	if len(v.repo.batches) != before {
		t.Fatalf("a refused batch was kept: %d, was %d", len(v.repo.batches), before)
	}
}
