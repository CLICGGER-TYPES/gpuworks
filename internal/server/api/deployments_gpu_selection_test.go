package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

func TestGPUSelectionEchoKeepsPlanConsent(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	model := automaticPlacementModel(t, st)
	rec := httptest.NewRecorder()
	body := fmt.Sprintf(`{"name":"legacy","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","replicas":1,"quick_params":{},"placement":{"tp":1,"gpu_indexes":[0]}}`, model)
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	var dep dto.Deployment
	if err := json.Unmarshal(rec.Body.Bytes(), &dep); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("create: %s", rec.Body)
	}
	for _, node := range []string{"auto-big", "auto-labelled"} {
		draft, _ := getDraft(t, h, dep.ID)
		if sel := draft.GPUSelection; sel == nil || sel.Cloneable || !sel.Editable || !slices.Equal(sel.Indexes, []int{0}) {
			t.Fatalf("draft selection: %+v", sel)
		}
		req := draft.Deployment
		req.NodeUUID = node
		req.StartTimeoutSec = 900
		req.Placement.GPUs, req.Placement.GPUIndexes = []int{0}, nil
		edit := dto.DeploymentEditRequest{Deployment: req, BaseRevision: draft.Revision, Apply: "none"}
		for _, preview := range []bool{true, false} {
			status, out := putEdit(t, h, dep.ID, edit, preview)
			if status != http.StatusOK {
				t.Fatalf("edit: %s", out)
			}
			if preview && node == "auto-big" {
				plan := decodePlan(t, out)
				if len(plan.Changes) != 1 || plan.Changes[0].Field != "start_timeout_sec" {
					t.Fatalf("unexpected changes: %+v", plan.Changes)
				}
			}
		}
		row, err := st.GetDeployment(dep.ID)
		if err != nil {
			t.Fatal(err)
		}
		pin, err := planning.ParsePlacement(row.Placement)
		if err != nil || pin.OperatorPinned() != (node == "auto-labelled") || !slices.Equal(pin.GPUIndexes, []int{0}) {
			t.Fatalf("pin on %s = %s, %v", node, row.Placement, err)
		}
	}
}
