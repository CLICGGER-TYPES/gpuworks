package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestEditDeploymentRename(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	instance, err := st.CreateInstance(&store.Instance{UUID: "rename-0", DeploymentID: dep.ID, NodeID: nodeIDOf(t, st, "auto-big"), State: proto.InstRunning})
	if err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	if slices.Contains(draft.Locked, "name") || !slices.Contains(draft.Locked, "served_name") {
		t.Fatalf("unexpected locked fields: %v", draft.Locked)
	}
	edit := dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}
	edit.Deployment.Name = "客服推理"
	status, body := putEdit(t, h, dep.ID, edit, true)
	if status != http.StatusOK {
		t.Fatalf("preview = %d %s", status, body)
	}
	want := dto.DeploymentChange{Field: "name", Layer: dto.DeploymentChangeLive, From: dep.Name, To: edit.Deployment.Name}
	if plan := decodePlan(t, body); plan.Restart || !slices.Equal(plan.Changes, []dto.DeploymentChange{want}) {
		t.Fatalf("rename plan = %s", body)
	}
	status, body = putEdit(t, h, dep.ID, edit, false)
	if status != http.StatusOK {
		t.Fatalf("save = %d %s", status, body)
	}
	routes, err := st.InTenant(store.DefaultTenantID).DeploymentsByServedName(dep.ServedName)
	if err != nil || len(routes) != 1 || routes[0].ID != dep.ID || routes[0].Name != edit.Deployment.Name {
		t.Fatalf("deployment under served name %q after rename = %v, %v", dep.ServedName, routes, err)
	}
	if current, err := st.InstanceByUUID(instance.UUID); err != nil || current.State != proto.InstRunning || routes[0].RestartRequestedAt != nil {
		t.Fatalf("rename scheduled a restart or lost the running instance: %v, %v", current, err)
	}
	if status, body := putEdit(t, h, dep.ID, edit, false); status != http.StatusConflict || !strings.Contains(body, ErrorDeploymentChanged) {
		t.Fatalf("save from pre-rename draft = %d %s", status, body)
	}
}

func TestRenameKeepsDistributedPlacement(t *testing.T) {
	check := func(t *testing.T, h *apiHandlers, id uint) {
		t.Helper()
		before, err := h.d.Store.GetDeployment(id)
		if err != nil {
			t.Fatal(err)
		}
		draft, _ := getDraft(t, h, id)
		draft.Deployment.Name = "new display name"
		status, body := putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision}, false)
		if status != http.StatusOK {
			t.Fatalf("save = %d %s", status, body)
		}
		plan := decodeEditResult(t, body).Plan
		if plan.Restart || len(plan.Changes) != 1 || plan.Changes[0].Field != "name" || plan.Changes[0].Layer != dto.DeploymentChangeLive {
			t.Fatalf("plan = %+v", plan)
		}
		after, err := h.d.Store.GetDeployment(id)
		if err != nil {
			t.Fatal(err)
		}
		if after.Name != draft.Deployment.Name || after.ServedName != before.ServedName || after.NodeIDs != before.NodeIDs || after.Placement != before.Placement || after.Replicas != before.Replicas || after.RestartRequestedAt != nil {
			t.Fatal("rename changed routing, ranks or restart state")
		}
	}
	t.Run("multi-node", func(t *testing.T) {
		r := newAutoRig(t, 4)
		dep := r.mustCreate(t, r.multiBody("multi", ""))
		check(t, &apiHandlers{d: Deps{Store: r.st}}, dep.ID)
	})
	t.Run("PD", func(t *testing.T) {
		h, modelID, _ := pdAPIFixture(t)
		rec := httptest.NewRecorder()
		h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(pdBody(modelID, pdOneEach, "")))))
		var dep dto.Deployment
		if err := json.Unmarshal(rec.Body.Bytes(), &dep); rec.Code != http.StatusCreated || err != nil {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
		check(t, h, dep.ID)
	})
}
