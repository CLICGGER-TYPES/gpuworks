package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// ascendSleepingFixture is an Ascend node with a sleepable vLLM deployment
// created the way an API client creates one: naming the node, not the
// vendor, and no placement. The deployment is under a held sleep order.
func ascendSleepingFixture(t *testing.T, name string) (*apiHandlers, *store.Store, uint) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, "edit_roundtrip_"+name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/qwen", Revision: "main", Name: "org/qwen", WeightBytes: 4 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterNode("npu-node", store.HashToken("token"), "npu-node"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus("npu-node", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "npu-node", Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "8.3"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "Ascend 910C", Vendor: "ascend", ArchID: "910C", MemoryTotalBytes: 64 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(fmt.Sprintf(
		`{"name":"npu-sleep","served_name":"npu-sleep","model_id":%d,"node_uuid":"npu-node","engine":"vllm","image":"quay.io/ascend/vllm-ascend:v0.30.0rc2-a3","sleepable":true,"quick_params":{}}`, model.ID)))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDeploymentSleep(created.ID, 1); err != nil {
		t.Fatal(err)
	}
	return h, st, created.ID
}

// An Ascend deployment created without naming its vendor enables priority
// scheduling by default, matching other supported vLLM targets.
func TestCreateNamingANodeEnablesPrioritySchedulingOnAscend(t *testing.T) {
	_, st, id := ascendSleepingFixture(t, "create_vendor")
	dep, err := st.GetDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	if !dep.PriorityScheduling {
		t.Fatal("an Ascend vLLM deployment should default priority scheduling on")
	}
}

// The edit form reads the draft and sends it back: a sleeping deployment's
// draft, sent back unchanged with its placement null, changes nothing and is
// not refused - both when priority scheduling is on and when a deployment
// stored with a switch its launch never ran with (conflicting scheduling
// policy) has startup turn that switch off (GWKS-596 P-6), so the stored
// switch, the draft's and the one the launch runs with are one value.
func TestSleepingDeploymentDraftRoundTripsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name           string
		conflictStored bool
		wantPriority   bool
	}{
		{"default priority on", false, true},
		{"stale priority on conflicting launch", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, id := ascendSleepingFixture(t, fmt.Sprintf("draft_%v", tc.conflictStored))
			if tc.conflictStored {
				if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Updates(map[string]any{
					"priority_scheduling": true,
					"extra_args":          "--scheduling-policy fcfs",
				}).Error; err != nil {
					t.Fatal(err)
				}
				// A database an earlier server wrote this row in: the
				// one-time step has not run on it yet.
				if err := st.DB().Where("name = ?", store.DataStepPriorityScheduling).Delete(&store.DataStep{}).Error; err != nil {
					t.Fatal(err)
				}
				if off, skipped, err := deployment.TurnOffUnrunPriorityScheduling(st); err != nil || off != 1 || len(skipped) != 0 {
					t.Fatalf("startup turned off %d deployment(s), err=%v; want the one stored on", off, err)
				}
			}
			draft, raw := getDraft(t, h, id)
			wantPriorityJSON := fmt.Sprintf(`"priority_scheduling":%v`, tc.wantPriority)
			for _, want := range []string{`"placement":null`, wantPriorityJSON, `"sleepable":true`} {
				if !strings.Contains(raw, want) {
					t.Fatalf("draft lacks %s\n%s", want, raw)
				}
			}
			// The draft sent back on the wire as it was read, not re-encoded
			// from the Go type.
			var wire struct {
				Deployment json.RawMessage `json:"deployment"`
				Revision   string          `json:"revision"`
			}
			if err := json.Unmarshal([]byte(raw), &wire); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"deployment":%s,"base_revision":%q}`, wire.Deployment, wire.Revision)
			status, answer := putEdit(t, h, id, body, true)
			if status != http.StatusOK {
				t.Fatalf("dry run = %d %s", status, answer)
			}
			if plan := decodePlan(t, answer); len(plan.Changes) != 0 || plan.Restart {
				t.Fatalf("an unchanged sleeping draft planned %s", answer)
			}
			status, answer = putEdit(t, h, id, body, false)
			if status != http.StatusOK {
				t.Fatalf("edit = %d %s", status, answer)
			}
			after, err := st.GetDeployment(id)
			if err != nil {
				t.Fatal(err)
			}
			if after.PriorityScheduling != tc.wantPriority || after.DesiredSleep != 1 {
				t.Fatalf("an unchanged edit moved priority=%v (want %v) sleep=%d", after.PriorityScheduling, tc.wantPriority, after.DesiredSleep)
			}
			if slices.Contains(deploymentEventCodes(t, st, id), store.EventDeploymentEdited) {
				t.Fatal("an edit that changed nothing was recorded")
			}
			// An edit of one field goes through on the sleeping deployment.
			edited := draft.Deployment
			edited.StartTimeoutSec = 900
			status, answer = putEdit(t, h, id, map[string]any{"deployment": edited, "base_revision": draft.Revision, "apply": "none"}, false)
			if status != http.StatusOK {
				t.Fatalf("edit of start_timeout_sec = %d %s", status, answer)
			}
			if after, _ = st.GetDeployment(id); after.StartTimeoutSec != 900 {
				t.Fatalf("start_timeout_sec = %d, want 900", after.StartTimeoutSec)
			}
		})
	}
}

// An edit that states the switch off stores it off, also on a row still
// stored on where the launch leaves it out: no stored value is kept in place
// of what the edit says (GWKS-571's "read back true after setting false").
func TestEditStoresThePrioritySwitchItStates(t *testing.T) {
	h, st, id := ascendSleepingFixture(t, "priority_stated")
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Updates(map[string]any{
		"priority_scheduling": true,
		"extra_args":          "--scheduling-policy fcfs",
	}).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, id)
	edited := draft.Deployment
	off := false
	edited.PriorityScheduling = &off
	status, answer := putEdit(t, h, id, map[string]any{"deployment": edited, "base_revision": draft.Revision, "apply": "none"}, false)
	if status != http.StatusOK {
		t.Fatalf("edit = %d %s", status, answer)
	}
	if after, err := st.GetDeployment(id); err != nil || after.PriorityScheduling {
		t.Fatalf("priority after an edit stating it off = %v err=%v", after.PriorityScheduling, err)
	}
}

func TestLegacyPriorityDraftFollowsChangedNodeRequirement(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	vendorNode(t, st, "new-ascend", "ascend", "cann", "910B4", 1, "192.0.2.73")
	// Restore the old deployment's requirements, which did not record a vendor.
	reqs := nodelabel.Requirements{nodelabel.KeyNode: {"auto-big"}}
	if err := st.SetDeploymentRequirements(dep.ID, reqs, store.PlacementSpread); err != nil {
		t.Fatal(err)
	}
	status, answer := putRequirements(t, h, dep.ID, `{"node_requirements":{"gpuworks.ai/node":["new-ascend"]}}`)
	if status != http.StatusOK {
		t.Fatalf("changing the node requirement = %d %s", status, answer)
	}
	draft, _ := getDraft(t, h, dep.ID)
	if draft.Deployment.NodeUUID != "new-ascend" || draft.Deployment.PriorityScheduling == nil || !*draft.Deployment.PriorityScheduling {
		t.Fatal("the draft must keep priority on for the newly pinned Ascend node")
	}
	status, answer = putEdit(t, h, dep.ID, map[string]any{"deployment": draft.Deployment, "base_revision": draft.Revision}, true)
	if status != http.StatusOK {
		t.Fatalf("preview of the unchanged draft = %d %s", status, answer)
	}
	explicit := draft.Deployment
	on := true
	explicit.PriorityScheduling = &on
	status, answer = putEdit(t, h, dep.ID, map[string]any{"deployment": explicit, "base_revision": draft.Revision, "apply": "none"}, false)
	if status != http.StatusOK {
		t.Fatalf("explicit priority on Ascend = %d %s", status, answer)
	}
	if after, err := st.GetDeployment(dep.ID); err != nil || !after.PriorityScheduling {
		t.Fatalf("stored priority should be on: err=%v", err)
	}
}

func TestLegacyStalePriorityCorrectionIsLive(t *testing.T) {
	h, st, id := ascendSleepingFixture(t, "legacy_priority_live")
	if err := st.SetDeploymentSleep(id, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDeploymentRequirements(id, nodelabel.Requirements{nodelabel.KeyNode: {"npu-node"}}, store.PlacementSpread); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Updates(map[string]any{
		"priority_scheduling": true,
		"extra_args":          "--scheduling-policy fcfs",
	}).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, id)
	status, answer := putEdit(t, h, id, map[string]any{"deployment": draft.Deployment, "base_revision": draft.Revision}, true)
	if status != http.StatusOK || decodePlan(t, answer).Restart {
		t.Fatalf("stale switch changed launch: %d %s", status, answer)
	}
}

func TestLegacyConflictingDraftEnforcesPriorityEligibility(t *testing.T) {
	h, st, id := ascendSleepingFixture(t, "legacy_priority_vendor")
	reqs, err := st.DeploymentRequirements(id)
	if err != nil {
		t.Fatal(err)
	}
	delete(reqs, nodelabel.KeyVendor)
	if err := st.SetDeploymentRequirements(id, reqs, store.PlacementSpread); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Updates(map[string]any{
		"priority_scheduling": true,
		"extra_args":          "--scheduling-policy fcfs",
	}).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, id)
	if draft.Deployment.PriorityScheduling == nil || *draft.Deployment.PriorityScheduling {
		t.Fatal("the draft must show priority off when launch arguments conflict")
	}
	edit := map[string]any{"deployment": draft.Deployment, "base_revision": draft.Revision, "apply": "none"}
	on := true
	explicit := draft.Deployment
	explicit.PriorityScheduling = &on
	preview, err := json.Marshal(struct {
		dto.DeployRequest
		DeploymentID uint `json:"deployment_id"`
	}{explicit, id})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.evaluate(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", bytes.NewReader(preview))))
	var evaluated dto.EvaluateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &evaluated); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || evaluated.PriorityScheduling == nil || evaluated.PriorityScheduling.OK ||
		evaluated.PriorityScheduling.Refusal == nil || evaluated.PriorityScheduling.Refusal.Code != "PRIORITY_SCHEDULING_POLICY_CONFLICT" {
		t.Fatalf("previewing priority on = %d %s", rec.Code, rec.Body)
	}
	status, answer := putEdit(t, h, id, map[string]any{"deployment": explicit, "base_revision": draft.Revision, "apply": "none"}, false)
	if status != http.StatusBadRequest || !strings.Contains(answer, "PRIORITY_SCHEDULING_POLICY_CONFLICT") {
		t.Fatalf("explicitly enabling priority = %d %s", status, answer)
	}
	status, answer = putEdit(t, h, id, edit, false)
	if status != http.StatusOK {
		t.Fatalf("resubmitting the draft = %d %s", status, answer)
	}
	after, err := st.GetDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	if after.PriorityScheduling {
		t.Fatal("saving the draft left the unsupported switch on")
	}
	explicit.Name, explicit.ServedName = "npu-priority-new", "npu-priority-new"
	create, err := json.Marshal(explicit)
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", bytes.NewReader(create))))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "PRIORITY_SCHEDULING_POLICY_CONFLICT") {
		t.Fatalf("creating with priority on = %d %s", rec.Code, rec.Body)
	}
}

// A key of the deployment (a field of the deployment's read model, or a
// sleep order's parameter) is not part of an edit: the edit is refused with
// the key's path, not as a body that is not JSON (GWKS-548). A value of the
// wrong type is refused by path too.
func TestEditRefusesAKeyTheRequestDoesNotTakeByName(t *testing.T) {
	h, _, id := ascendSleepingFixture(t, "unknown_key")
	draft, raw := getDraft(t, h, id)
	var wire struct {
		Deployment map[string]json.RawMessage `json:"deployment"`
	}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key, value, code, field string
	}{
		{"read model field", "sleep_wakes_on_request", "true", ErrorRequestFieldUnknown, "deployment.sleep_wakes_on_request"},
		{"sleep state", "sleep_held", "true", ErrorRequestFieldUnknown, "deployment.sleep_held"},
		{"sleep order parameter", "wake_on_request", "true", ErrorRequestFieldUnknown, "deployment.wake_on_request"},
		{"wrong type", "replicas", `"2"`, ErrorRequestFieldType, "deployment.replicas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment := map[string]json.RawMessage{}
			for key, value := range wire.Deployment {
				deployment[key] = value
			}
			deployment[tc.key] = json.RawMessage(tc.value)
			encoded, err := json.Marshal(map[string]any{"deployment": deployment, "base_revision": draft.Revision})
			if err != nil {
				t.Fatal(err)
			}
			status, body := putEdit(t, h, id, string(encoded), true)
			var refusal struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal([]byte(body), &refusal); err != nil {
				t.Fatal(err)
			}
			if status != http.StatusBadRequest || refusal.Code != tc.code || refusal.Params["field"] != tc.field {
				t.Fatalf("edit with %s = %d %s, want 400 %s on %s", tc.key, status, body, tc.code, tc.field)
			}
		})
	}
}
