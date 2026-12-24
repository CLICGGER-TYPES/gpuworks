package store

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A placement's writes commit only while the term that decided it holds the
// scheduling generation: once another process's term has begun on the same
// database, the instance rows and a deployment's replica list or placement
// are refused as stale and nothing is written or announced, while the new
// term's own writes commit (ADR 0109 decision 2, GWKS-785).
//
//	go test ./internal/server/store -count=1 -run '^TestPlacementWritesCommitOnlyInTheCurrentTerm$'
func TestPlacementWritesCommitOnlyInTheCurrentTerm(t *testing.T) {
	const name = "store_placement_term"
	old, err := Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	node, err := old.RegisterNode("term-node", HashToken("term-token"), "term")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := old.CreateDeployment(&Deployment{ModelID: 1, NodeID: node.ID, State: "active", Placement: `{"tp":1}`})
	if err != nil {
		t.Fatal(err)
	}
	if err := old.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := old.CreateInstances(t.Context(), []*Instance{{UUID: "in-term", DeploymentID: dep.ID, NodeID: node.ID}}, nil); err != nil {
		t.Fatalf("a placement in the current term: %v", err)
	}

	current, err := Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = current.Close() })
	if err := current.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	sub := old.Bus.Subscribe(16, "instance", "deployment")
	t.Cleanup(sub.Close)

	err = old.CreateInstances(t.Context(), []*Instance{{UUID: "stale", DeploymentID: dep.ID, NodeID: node.ID}}, [][]InstanceModelFile{{{ModelID: 1, ModelFileID: 7, HostPath: "/models/m"}}})
	if !errors.Is(err, ErrStaleSchedulingGeneration) {
		t.Fatalf("instance rows from a superseded term = %v, want ErrStaleSchedulingGeneration", err)
	}
	if _, err := current.InstanceByUUID("stale"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the superseded term's instance = %v, want it not written", err)
	}
	var reads int64
	if err := current.DB().Model(&InstanceModelFile{}).Count(&reads).Error; err != nil || reads != 0 {
		t.Fatalf("model file records of the refused placement = %d err=%v", reads, err)
	}
	err = old.ScheduleDeploymentReplicaUnits(t.Context(), dep.ID, ReplicaUnitsPatch{From: dep.Placement, Placement: `{"tp":2}`, NodeIDs: "[9]", NodeID: 9, Replicas: 2})
	if !errors.Is(err, ErrStaleSchedulingGeneration) {
		t.Fatalf("replica list from a superseded term = %v, want ErrStaleSchedulingGeneration", err)
	}
	err = old.ScheduleDeploymentPlacement(t.Context(), dep.ID, dep.Placement, `{"tp":4}`, "[9]", 9)
	if !errors.Is(err, ErrStaleSchedulingGeneration) {
		t.Fatalf("placement from a superseded term = %v, want ErrStaleSchedulingGeneration", err)
	}
	stored, err := current.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Placement != `{"tp":1}` || stored.NodeID != node.ID || stored.Replicas != dep.Replicas {
		t.Fatalf("deployment after the refused writes = placement %s node %d replicas %d, want it unchanged", stored.Placement, stored.NodeID, stored.Replicas)
	}
	select {
	case ev := <-sub.C():
		t.Fatalf("a refused write was announced: %+v", ev)
	default:
	}

	if err := current.CreateInstances(t.Context(), []*Instance{{UUID: "new-term", DeploymentID: dep.ID, NodeID: node.ID}}, nil); err != nil {
		t.Fatalf("a placement in the new term: %v", err)
	}
	if err := current.ScheduleDeploymentPlacement(t.Context(), dep.ID, dep.Placement, `{"tp":4}`, "[9]", 9); err != nil {
		t.Fatalf("a placement move in the new term: %v", err)
	}
	if err := current.ScheduleDeploymentReplicaUnits(t.Context(), dep.ID, ReplicaUnitsPatch{From: `{"tp":4}`, Placement: `{"tp":2}`, NodeIDs: "[9]", NodeID: 9, Replicas: 2}); err != nil {
		t.Fatalf("a replica list move in the new term: %v", err)
	}
	stored, err = current.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Placement != `{"tp":2}` || stored.NodeID != 9 || stored.Replicas != 2 {
		t.Fatalf("deployment after the new term's writes = placement %s node %d replicas %d", stored.Placement, stored.NodeID, stored.Replicas)
	}
}
