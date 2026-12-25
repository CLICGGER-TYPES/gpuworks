package controller

import (
	"context"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1114: a pool deployment waited for its node's one card, was placed
// when the card came back, and was then scaled from one replica to two
// within the same pending window. The second replica is refused for the
// reason the first one waited for, but it is a new wait: the replica placed
// in between ended the first one, so the refusal is written at once instead
// of being held back as a repeat for the rest of the window (ten minutes by
// default), during which the deployment showed one of two replicas and
// nothing since the order that said why. Passes after it are repeats again.
func TestARefusalAfterAPlacementIsNotARepeatOfTheWaitBeforeIt(t *testing.T) {
	st, hub, nodes, model := poolFixture(t, "scale_up_new_wait", 1, 1)
	holder := poolDeployment(t, st, model, nodes[0].ID, 1, store.PlacementSpread, nil)
	c := New(st, hub, nil)
	reconcile := func(id uint) {
		t.Helper()
		if err := c.reconcileDeployment(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(holder.ID)
	held, err := st.InstancesForDeployment(holder.ID)
	if err != nil || len(held) != 1 {
		t.Fatalf("holder instances = %+v %v, want one", held, err)
	}
	dep, err := createTestDeploymentWithRequirements(t, st, &store.Deployment{
		Name: "scaled", ModelID: model.ID, NodeID: nodes[0].ID, ServedName: "scaled", Engine: "vllm",
		Placement: `{"tp":1}`, QuickParams: `{"max_model_len":512}`, Replicas: 1, PlacementStrategy: store.PlacementSpread,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	refusals := func() int {
		t.Helper()
		return len(eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable))
	}
	reconcile(dep.ID)
	if got := refusals(); got != 1 {
		t.Fatalf("refusals while the card is held = %d, want 1", got)
	}
	// The holder goes; the waiting replica takes its card.
	if err := st.DeleteInstance(held[0].UUID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteDeployment(holder.ID); err != nil {
		t.Fatal(err)
	}
	reconcile(dep.ID)
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(insts) != 1 {
		t.Fatalf("instances once the card is free = %+v %v, want one", insts, err)
	}
	if err := st.SetInstanceState(insts[0].UUID, proto.InstRunning, ""); err != nil {
		t.Fatal(err)
	}
	if got := refusals(); got != 1 {
		t.Fatalf("refusals after the placement = %d, want still 1", got)
	}

	// A minute on: past refusalChangeFloor, well inside the pending window.
	c.now = func() time.Time { return time.Now().Add(time.Minute) }
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	reconcile(dep.ID)
	if insts, _ := st.InstancesForDeployment(dep.ID); len(insts) != 1 {
		t.Fatalf("instances after the scale-up = %d, want the one the card holds", len(insts))
	}
	if got := refusals(); got != 2 {
		t.Fatalf("refusals after the scale-up = %d, want 2: the replica placed in between ended the first wait", got)
	}
	// The wait that follows is throttled like any other.
	for range 3 {
		reconcile(dep.ID)
	}
	if got := refusals(); got != 2 {
		t.Fatalf("refusals after repeated passes = %d, want 2", got)
	}
}
