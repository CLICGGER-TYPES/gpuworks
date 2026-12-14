package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An edit that replaces a deployment under a sleep order and wakes it is the
// operator's wake order: WAKE_ORDERED is on the deployment's timeline with
// the edit, naming the instances that were asleep, as POST /wake records it,
// so a sleep's guard counts the wake from it (ADR 0059 decision 8).
func TestAnEditThatWakesRecordsTheWakeOrder(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	if _, err := st.CreateInstance(&store.Instance{UUID: "edit-asleep", DeploymentID: dep.ID, NodeID: nodeIDOf(t, st, "auto-big"), State: proto.InstRunning,
		DesiredStateJSON: `{"uuid":"edit-asleep","desired_sleep":1}`}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDeploymentSleep(dep.ID, 1); err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	edit := draft.Deployment
	edit.QuickParams = cloneAnyMap(edit.QuickParams)
	edit.QuickParams["max_model_len"] = 4096
	status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision, Apply: "all", Wake: true}, false)
	if status != http.StatusOK {
		t.Fatalf("edit with wake = %d %s", status, body)
	}
	rows, err := st.DeploymentEventsByCode(dep.ID, []string{store.EventWakeOrdered}, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("WAKE_ORDERED rows %+v err %v, want the edit's wake", rows, err)
	}
	var params struct {
		Instances []string `json:"instances"`
	}
	if err := json.Unmarshal([]byte(rows[0].Data), &params); err != nil || !slices.Equal(params.Instances, []string{"edit-asleep"}) {
		t.Fatalf("WAKE_ORDERED data %s (%v), want the instance that was asleep", rows[0].Data, err)
	}
	if got, _ := st.GetDeployment(dep.ID); got.DesiredSleep != 0 {
		t.Fatalf("desired_sleep %d after the wake", got.DesiredSleep)
	}
}
