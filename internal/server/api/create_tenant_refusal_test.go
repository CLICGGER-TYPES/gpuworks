package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestCreateRefusal' ./internal/server/api/

// An automatic create asks for a dGPU quota no node of the fleet offers,
// and is refused over the node the server judged. Node names are visible to
// every tenant (ADR 0136) and the refusal holds nothing else of the
// platform's, so a second tenant's admin and member read it exactly as the
// default tenant's callers do.
func TestCreateRefusalNamingOnlyANodeReadsTheSameInAnotherTenant(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	body := fmt.Sprintf(`{"name":"tenant-create","model_id":%d,"engine":"vllm","image":"example/vllm:test","placement_mode":"auto","vram_limit_gib":16,"quick_params":{}}`, modelID)
	create := func(tenant uint, role string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: auth.Claims{UserID: 7, Username: "dora", Role: role, TenantID: tenant}}))
		rec := httptest.NewRecorder()
		h.createDeployment(rec, r)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	const refusal = `{"code":"DEPLOYMENT_NEVER_FITS","error":"no node the deployment may run on could fit a replica even with nothing else on it",` +
		`"params":{"detail":"","node":"auto-labelled","pool":3,"reason":"partition_unavailable","reason_params":null,"shapes":2}}`
	for _, caller := range []struct {
		tenant uint
		role   string
	}{{1, auth.RoleAdmin}, {2, auth.RoleAdmin}, {2, "user"}} {
		if code, got := create(caller.tenant, caller.role); code != http.StatusBadRequest || got != refusal {
			t.Errorf("tenant %d's %s create = %d %s, want 400 %s", caller.tenant, caller.role, code, got, refusal)
		}
	}
	if deps, err := st.InTenant(2).ListDeployments(); err != nil || len(deps) != 0 {
		t.Errorf("tenant 2's deployments = %v (%v), want none written", deps, err)
	}
}

// A create that names a node whose mount of the chosen storage failed is
// refused over that storage. The default tenant's callers read the storage,
// its id, the node's own report and the diagnostics. A second tenant's admin
// and member read the same status, code, node and reason, without the
// storage, its id, the diagnostics, or the English text that spells the
// storage's name.
func TestCreateRefusalOverAStorageHidesItFromAnotherTenant(t *testing.T) {
	h, model, node, cache := storageFallbackFixture(t)
	all := true
	if _, err := h.d.Store.UpdateStorage(cache.ID, store.StoragePatch{AllNodes: &all}); err != nil {
		t.Fatal(err)
	}
	if err := h.d.Store.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: cache.ID, State: proto.StorageStateFailed, Reason: "not_mounted"}}}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"model_id":%d,"node_uuid":%q,"engine":"vllm","image":"vllm/vllm-openai:latest","model_source":{"storage_id":%d}}`, model.ID, node.UUID, cache.ID)
	create := func(tenant uint, role string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: auth.Claims{UserID: 7, Username: "dora", Role: role, TenantID: tenant}}))
		rec := httptest.NewRecorder()
		h.createDeployment(rec, r)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	const platform = `{"code":"STORAGE_UNAVAILABLE_ON_NODE","diagnostics":{"checks":[` +
		`{"id":"model-storage:1:2:2","status":"fail","message":{"code":"STORAGE_UNAVAILABLE_ON_NODE","params":{"action":"refused","model":"model","model_id":1,"node":"new-node","node_id":2,"node_uuid":"new-node","observer":"agent_report","reason":"not_mounted","state":"failed","storage":"team-cache","storage_id":2},"message":"The node reports that this storage is not usable"}},` +
		`{"id":"model-path:1:2:2","status":"skip","message":{"code":"MODEL_SOURCE_UNAVAILABLE","params":{"action":"refused","model":"model","model_id":1,"node":"new-node","node_id":2,"node_uuid":"new-node","observer":"control_plane","reason":"storage_access_required","storage":"team-cache","storage_id":2},"message":"Model-path readability has not been checked because storage access is unavailable"},"blocked_by":["model-storage:1:2:2"]},` +
		`{"id":"model-record:1:2:2","status":"pass","message":{"code":"MODEL_SOURCE_UNAVAILABLE","params":{"action":"refused","model":"model","model_id":1,"node":"new-node","node_id":2,"node_uuid":"new-node","observer":"control_plane","reason":"model_record_ready","state":"present","storage":"team-cache","storage_id":2},"message":"A complete model copy is recorded in this storage"}}]},` +
		`"error":"storage team-cache is not usable on node new-node","params":{"node":"new-node","node_id":2,"reason":"storage_unavailable","storage":"team-cache","storage_id":2}}`
	if code, got := create(1, auth.RoleAdmin); code != http.StatusConflict || got != platform {
		t.Errorf("the default tenant's create = %d %s, want 409 %s", code, got, platform)
	}
	const tenant = `{"code":"STORAGE_UNAVAILABLE_ON_NODE","error":"the platform refused the request; its reason is not shown to this account",` +
		`"params":{"node":"new-node","node_id":2,"reason":"storage_unavailable"}}`
	for _, role := range []string{auth.RoleAdmin, "user"} {
		if code, got := create(2, role); code != http.StatusConflict || got != tenant {
			t.Errorf("tenant 2's %s create = %d %s, want 409 %s", role, code, got, tenant)
		}
	}
}
