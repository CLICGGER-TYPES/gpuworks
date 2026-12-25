package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestMultiNodeRequestChecksReplicaRanksBeforeCreate(t *testing.T) {
	r := newAutoRig(t, 2)
	body := func(name, unitFields string) string {
		return fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","quick_params":{"max_model_len":4096},"nnodes":2,"node_uuids":["au-1","au-2"],"placement":{"tp":2,"gpus":[]%s}}`, name, name, r.modelID, unitFields)
	}

	invalid := body("flat-ranks", `,"units":[{"node_uuid":"au-1","gpus":[0]},{"node_uuid":"au-2","gpus":[1]}]`)
	const field = "placement.units[0].followers"
	status, raw, preview := autoEvaluate(t, r, invalid)
	errs := fieldErrorsOf(t, raw)
	if status != http.StatusOK || preview.OK || len(errs) != 1 || errs[0].Code != ErrorReplicaUnitRanks || errs[0].Field != field {
		t.Errorf("invalid preview = %d ok=%v errors=%+v", status, preview.OK, errs)
	}
	rec, _ := r.create(t, invalid)
	refusal := decodeRefusal(t, rec.Body.String())
	if rec.Code != http.StatusBadRequest || refusal.Code != ErrorReplicaUnitRanks || refusal.Params["field"] != field || refusal.Params["ranks"] != float64(1) || refusal.Params["want"] != float64(2) {
		t.Errorf("invalid create = %d %s", rec.Code, rec.Body)
	}
	if count := r.deployments(t); count != 0 {
		t.Errorf("invalid request created %d deployments", count)
	}

	const good = `{"node_uuid":"au-1","followers":[{"node_uuid":"au-2"}]}`
	for _, tc := range []struct{ name, units, code, field string }{
		{"extra-rank", `{"node_uuid":"au-1","followers":[{"node_uuid":"au-2"},{"node_uuid":"au-3"}]}`, ErrorReplicaUnitRanks, field},
		{"second-flat", good + `,{"node_uuid":"au-2"}`, ErrorReplicaUnitRanks, "placement.units[1].followers"},
		{"two-units", good + "," + good, ErrorDistributedReplicaCount, "replicas"},
		{"leader-gpu", `{"node_uuid":"au-1","gpus":[0],"followers":[{"node_uuid":"au-2"}]}`, ErrorReplicaUnitGPUs, "placement.units[0].gpus"},
		{"follower-gpu", `{"node_uuid":"au-1","followers":[{"node_uuid":"au-2","gpus":[1]}]}`, ErrorReplicaUnitGPUs, "placement.units[0].followers[0].gpus"},
		{"duplicate", strings.Replace(good, "au-2", "au-1", 1), ErrorReplicaUnitNode, "placement.units[0].followers[0].node_uuid"},
		{"mismatch", strings.Replace(good, "au-2", "au-3", 1), ErrorReplicaUnitNode, "placement.units[0].followers[0].node_uuid"},
		{"empty", strings.Replace(good, "au-1", "", 1), ErrorReplicaUnitNode, "placement.units[0].node_uuid"},
		{"automatic", strings.Replace(good, "au-1", "au-3", 1), ErrorReplicaUnitNode, "placement.units[0].node_uuid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := body(tc.name, `,"units":[`+tc.units+"]")
			if tc.name == "automatic" {
				request = strings.Replace(request, `{"name"`, `{"placement_mode":"auto","name"`, 1)
			}
			status, raw, preview := autoEvaluate(t, r, request)
			if status != http.StatusOK || preview.OK || !hasFieldError(fieldErrorsOf(t, raw), tc.field, tc.code) {
				t.Fatalf("preview = %d %s", status, raw)
			}
			rec, _ := r.create(t, request)
			refusal := decodeRefusal(t, rec.Body.String())
			if rec.Code != http.StatusBadRequest || refusal.Code != tc.code || r.deployments(t) != 0 {
				t.Fatalf("create = %d %s", rec.Code, rec.Body)
			}
			if tc.name == "second-flat" && (refusal.Params["index"] != float64(1) || refusal.Params["replica"] != float64(2)) {
				t.Fatal(refusal.Params)
			}
		})
	}

	for _, tc := range []struct{ name, units string }{
		{"node-list", ""},
		{"leader-with-follower", `,"units":[{"node_uuid":"au-1","followers":[{"node_uuid":"au-2"}]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid := body(tc.name, tc.units)
			status, raw, preview := autoEvaluate(t, r, valid)
			if status != http.StatusOK || !preview.OK {
				t.Fatalf("valid preview = %d ok=%v errors=%+v", status, preview.OK, fieldErrorsOf(t, raw))
			}
			out := r.mustCreate(t, valid)
			dep := r.storedDeployment(t, out.ID)
			units := planning.ReplicaUnitsOf(dep, []string{"au-1", "au-2"})
			if len(units) != 1 || units[0].NodeUUID != "au-1" || len(units[0].Followers) != 1 || units[0].Followers[0].NodeUUID != "au-2" {
				t.Fatalf("stored replica topology = %+v", units)
			}
		})
	}
}

func TestEditingLegacyIncompleteRankUnits(t *testing.T) {
	r := newAutoRig(t, 2)
	dep := r.mustCreate(t, r.multiBody("legacy-ranks", ""))
	stored := multiReplicaDraft(t, r, dep.ID).Deployment.Placement
	stored.Units = []planning.PDUnit{{NodeUUID: "au-1"}}
	if err := r.st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("placement", jsonOf(t, stored)).Error; err != nil {
		t.Fatal(err)
	}
	draft := multiReplicaDraft(t, r, dep.ID)
	edit := draft.Deployment
	if len(edit.Placement.Units) != 1 || len(edit.Placement.Units[0].Followers) != 0 {
		t.Fatal("expected legacy partial unit")
	}
	preview := r.evaluateBody(t, jsonOf(t, dto.EvaluateRequest{DeployRequest: edit, DeploymentID: dep.ID}))
	if !preview.OK {
		t.Fatalf("legacy preview = %+v", preview.Errors)
	}
	rec := r.do(r.session, http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d", dep.ID), jsonOf(t, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision, Apply: "none"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy edit = %d %s", rec.Code, rec.Body)
	}
}
