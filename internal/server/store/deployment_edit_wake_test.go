package store

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// An edit that wakes the deployment is a wake order like OrderWake's: its
// timeline entry (WAKE_ORDERED, naming the instances under a sleep order
// then) is written in the same transaction, so a sleep's guard counts the
// wake's limit from it (ADR 0059 decision 8). An edit whose write
// fails leaves no entry, and one that wakes nothing asleep writes none.
func TestEditDeploymentWakeWritesItsOrderWithIt(t *testing.T) {
	asleep := Instance{UUID: "ew-asleep", State: proto.InstRunning, DesiredStateJSON: `{"uuid":"ew-asleep","desired_sleep":2}`}
	wake := WakeRecord{Code: EventWakeOrdered, Params: map[string]any{"actor": "op"}}

	t.Run("written with the wake", func(t *testing.T) {
		st, read := editFixture(t, DeployActive, asleep)
		if err := st.SetDeploymentSleep(read.ID, 2); err != nil {
			t.Fatal(err)
		}
		read, _ = st.GetDeployment(read.ID)
		next := *read
		next.QuickParams = `{"max_model_len":4096}`
		before := time.Now().UTC().Add(-time.Second)
		if _, err := st.EditDeployment(read, readReqs(t, st, read.ID), DeploymentEdit{Next: &next, Apply: EditApplyNone, Wake: true, WakeRecord: wake}); err != nil {
			t.Fatal(err)
		}
		at, ok, err := st.LatestWakeOrderAt(read.ID, []string{"ew-asleep"}, before)
		if err != nil || !ok || at.Before(before) {
			t.Fatalf("wake order on the timeline: at %v ok %v err %v, want the edit's", at, ok, err)
		}
		rows, err := st.DeploymentEventsByCode(read.ID, []string{EventWakeOrdered}, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("WAKE_ORDERED rows %v err %v, want one", rows, err)
		}
		var params struct {
			Instances []string `json:"instances"`
			Actor     string   `json:"actor"`
		}
		if err := json.Unmarshal([]byte(rows[0].Data), &params); err != nil || !slices.Equal(params.Instances, []string{"ew-asleep"}) || params.Actor != "op" {
			t.Fatalf("WAKE_ORDERED data %s (%v), want the instance asleep and the actor", rows[0].Data, err)
		}
		if rows[0].Kind != EventKindLifecycle {
			t.Fatalf("WAKE_ORDERED kind %q, want %q as the operator's wake writes it", rows[0].Kind, EventKindLifecycle)
		}
	})
	t.Run("rolled back with the edit", func(t *testing.T) {
		st, read := editFixture(t, DeployActive, asleep)
		if err := st.SetDeploymentSleep(read.ID, 2); err != nil {
			t.Fatal(err)
		}
		read, _ = st.GetDeployment(read.ID)
		next := *read
		next.QuickParams = `{"max_model_len":4096}`
		if _, err := st.EditDeployment(read, readReqs(t, st, read.ID), DeploymentEdit{Next: &next, Apply: "sideways", Wake: true, WakeRecord: wake}); err == nil {
			t.Fatal("unknown apply accepted")
		}
		if rows, _ := st.DeploymentEventsByCode(read.ID, []string{EventWakeOrdered}, 10); len(rows) != 0 {
			t.Fatalf("WAKE_ORDERED %v written by an edit that rolled back", rows)
		}
		if got, _ := st.GetDeployment(read.ID); got.DesiredSleep != 2 {
			t.Fatalf("desired_sleep %d after the rollback", got.DesiredSleep)
		}
	})
	t.Run("nothing asleep, no entry", func(t *testing.T) {
		st, read := editFixture(t, DeployActive, Instance{UUID: "ew-awake", State: proto.InstRunning, DesiredStateJSON: `{"uuid":"ew-awake","desired_sleep":0}`})
		next := *read
		next.QuickParams = `{"max_model_len":4096}`
		if _, err := st.EditDeployment(read, readReqs(t, st, read.ID), DeploymentEdit{Next: &next, Apply: EditApplyNone, Wake: true, WakeRecord: wake}); err != nil {
			t.Fatal(err)
		}
		if rows, _ := st.DeploymentEventsByCode(read.ID, []string{EventWakeOrdered}, 10); len(rows) != 0 {
			t.Fatalf("WAKE_ORDERED %v for an edit that woke nothing asleep", rows)
		}
	})
}
