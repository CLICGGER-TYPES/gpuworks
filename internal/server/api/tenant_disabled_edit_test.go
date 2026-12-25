package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An edit of a disabled tenant's deployment that adds replicas or restarts
// it, and a restart asked for on its own (of the deployment or of one
// replica), answer 409 TENANT_DISABLED and
// write nothing, even from a caller whose credential this process checked
// before it read the disable; an edit of the configuration alone is served.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestADisabledTenantsEditsAndRestartsAreRefused' ./internal/server/api/
func TestADisabledTenantsEditsAndRestartsAreRefused(t *testing.T) {
	h, st, dep := unappliedFixture(t)
	draft, _ := getDraft(t, h, dep.ID)
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	carol, err := st.InTenant(2).CreateLocalUser("carol", "", "tenant-two-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"deployments", "instances"} {
		column := "deployment_id"
		if table == "deployments" {
			column = "id"
		}
		if err := st.DB().Exec(`UPDATE `+table+` SET tenant_id = 2 WHERE `+column+` = ?`, dep.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DB().Exec(`UPDATE deployments SET owner_account_id = ? WHERE id = ?`, carol.ID, dep.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.LoadTenantStates(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`UPDATE tenants SET disabled_at = ?, disable_reason = ? WHERE id = 2`, time.Now().UTC(), store.LockReasonAdmin).Error; err != nil {
		t.Fatal(err)
	}
	member := auth.Claims{UserID: carol.ID, Username: "carol", Role: "admin", TenantID: 2}
	before := mustDeployment(t, st, dep.ID)
	call := func(handler http.HandlerFunc, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, as(withID(httptest.NewRequest(method, path, strings.NewReader(string(mustJSON(t, body)))), dep.ID), member))
		return rec
	}
	path := fmt.Sprintf("/api/v1/deployments/%d", dep.ID)
	grown := draft.Deployment
	grown.Replicas = draft.Deployment.Replicas + 1
	relaunched := draft.Deployment
	relaunched.QuickParams = cloneAnyMap(relaunched.QuickParams)
	relaunched.QuickParams["max_model_len"] = 4096
	for name, body := range map[string]any{
		"an edit adding a replica": dto.DeploymentEditRequest{Deployment: grown, BaseRevision: draft.Revision, Apply: string(store.EditApplyNone)},
		"an edit restarting it":    dto.DeploymentEditRequest{Deployment: relaunched, BaseRevision: draft.Revision, Apply: string(store.EditApplyAll)},
	} {
		if rec := call(h.editDeployment, http.MethodPut, path, body); rec.Code != http.StatusConflict || rec.Body.String() != tenantDisabledJSON+"\n" {
			t.Errorf("%s = %d %s, want 409 %s", name, rec.Code, rec.Body, tenantDisabledJSON)
		}
	}
	for _, strategy := range []string{deployment.RestartRolling, deployment.RestartAll} {
		if rec := call(h.restartDeployment, http.MethodPost, path+"/restart", map[string]string{"strategy": strategy}); rec.Code != http.StatusConflict || rec.Body.String() != tenantDisabledJSON+"\n" {
			t.Errorf("restart %s = %d %s, want 409 %s", strategy, rec.Code, rec.Body, tenantDisabledJSON)
		}
	}
	restart := httptest.NewRequest(http.MethodPost, "/api/v1/instances/unapplied-0/restart", nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("uuid", "unapplied-0")
	restart = restart.WithContext(context.WithValue(restart.Context(), chi.RouteCtxKey, routeCtx))
	rec := httptest.NewRecorder()
	h.restartInstance(rec, as(restart, member))
	if rec.Code != http.StatusConflict || rec.Body.String() != tenantDisabledJSON+"\n" {
		t.Errorf("a replica's restart = %d %s, want 409 %s", rec.Code, rec.Body, tenantDisabledJSON)
	}
	after := mustDeployment(t, st, dep.ID)
	if after.Replicas != before.Replicas || after.QuickParams != before.QuickParams || after.RestartRequestedAt != nil {
		t.Fatalf("the deployment = %+v, want it as before", after)
	}
	if inst, err := st.InstanceByUUID("unapplied-0"); err != nil || inst.State != proto.InstRunning {
		t.Fatalf("the replica = %+v %v, want it still running", inst, err)
	}
	if rec := call(h.editDeployment, http.MethodPut, path, dto.DeploymentEditRequest{Deployment: relaunched, BaseRevision: draft.Revision, Apply: string(store.EditApplyNone)}); rec.Code != http.StatusOK {
		t.Fatalf("an edit of the configuration alone = %d %s, want it served", rec.Code, rec.Body)
	}
	// Once the tenant is enabled, the same replica's restart is served.
	if _, err := st.EnableTenant(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.restartInstance(rec, as(restart, member))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("a replica's restart after the enable = %d %s, want 202", rec.Code, rec.Body)
	}
}
