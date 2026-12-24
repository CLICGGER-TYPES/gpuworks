package controller

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// passOf reads a deployment the way a reconcile pass does, up to where the
// pass decides whether to move its units.
func (f *failoverFixture) passOf(t *testing.T, id uint) (*unitDeployment, planning.UnitMatch) {
	t.Helper()
	dep, err := f.st.GetDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	deployment, ok, err := f.c.prepareUnits(dep, nil)
	if err != nil || !ok {
		t.Fatalf("prepare = %v %v", ok, err)
	}
	insts, err := f.st.InstancesForDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	deployment.insts = insts
	return deployment, planning.MatchUnits(deployment.units, insts, deployment.nodeUUIDs, dep.PlacementStrategy)
}

// operatorPins is the write that lands between a pass's read and its own: an
// operator changes the placement (a field the pass does not touch) and
// nothing else. It answers the placement as the operator left it.
func (f *failoverFixture) operatorPins(t *testing.T, id uint) string {
	t.Helper()
	dep, err := f.st.GetDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	edited := `{"operator":"edit",` + dep.Placement[1:]
	if err := f.st.SetDeploymentPlacement(id, dep.Placement, edited, dep.NodeIDs, dep.NodeID); err != nil {
		t.Fatal(err)
	}
	return edited
}

// keptForTheNextPass checks what a pass that lost to another write leaves:
// the other write, no event of its own move, and the deployment queued.
func (f *failoverFixture) keptForTheNextPass(t *testing.T, id uint, moved bool, err error, edited, event string, events int) {
	t.Helper()
	if err != nil || !moved {
		t.Fatalf("moved=%v err=%v, want the pass ended", moved, err)
	}
	dep, err := f.st.GetDeployment(id)
	if err != nil {
		t.Fatal(err)
	}
	if dep.Placement != edited {
		t.Fatalf("placement = %s, want the operator's kept: %s", dep.Placement, edited)
	}
	if got := eventCodes(t, f.st, id, event); len(got) != events {
		t.Fatalf("%s events = %v, want %d", event, got, events)
	}
	if !pendingInQueue(f.c, depKey(id)) {
		t.Fatal("the deployment is not queued to be read again")
	}
}

// The controller moves units only on the placement it read. An operator's
// change that lands in between stays, the pass ends, and the next one
// decides on the changed placement.
//
//	go test ./internal/server/controller -count=1 -run '^TestUnitMovesKeepAnOperatorsConcurrentChange$'
func TestUnitMovesKeepAnOperatorsConcurrentChange(t *testing.T) {
	t.Run("node lost, then back", func(t *testing.T) {
		f := newFailoverFixture(t, "conflict-failover", 3)
		dep := f.multiNode(t, "conflict-failover")
		f.settle(t, dep.ID, 2)
		f.lose(t, f.nodes[1], 11*time.Minute)
		deployment, match := f.passOf(t, dep.ID)
		edited := f.operatorPins(t, dep.ID)
		clearQueue(f.c)
		moved, err := f.c.failoverNamedUnits(t.Context(), deployment, match)
		f.keptForTheNextPass(t, dep.ID, moved, err, edited, EventNodeReplaced, 0)
		if moves := f.c.failover.get(dep.ID); len(moves) != 0 {
			t.Fatalf("moves remembered of a write that did not land: %+v", moves)
		}
		f.reconcile(t, dep.ID)
		if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[2].UUID {
			t.Fatalf("units after the next pass = %v, want the lost rank on %s", got, f.nodes[2].UUID)
		}

		f.restore(t, f.nodes[1])
		deployment, match = f.passOf(t, dep.ID)
		edited = f.operatorPins(t, dep.ID)
		clearQueue(f.c)
		moved, err = f.c.failoverNamedUnits(t.Context(), deployment, match)
		f.keptForTheNextPass(t, dep.ID, moved, err, edited, EventNodeReplaceReverted, 0)
		f.reconcile(t, dep.ID)
		if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[1].UUID {
			t.Fatalf("units after the next pass = %v, want the move undone to %s", got, f.nodes[1].UUID)
		}
	})

	t.Run("automatic re-pick", func(t *testing.T) {
		f := newFailoverFixture(t, "conflict-repick", 3)
		dep := f.multiNode(t, "conflict-repick")
		f.auto(t, dep)
		f.occupy(t, f.nodes[1], "conflict-repick-other")
		deployment, _ := f.passOf(t, dep.ID)
		edited := f.operatorPins(t, dep.ID)
		clearQueue(f.c)
		moved, err := f.c.autoPlaceUnit(t.Context(), deployment, f.model, planning.UnitSlot{Unit: deployment.units[0]}, nil)
		f.keptForTheNextPass(t, dep.ID, moved, err, edited, EventUnitPlaced, 0)
		// No back-off either: nothing was wrong with the pick.
		f.reconcile(t, dep.ID)
		if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[2].UUID {
			t.Fatalf("units after the next pass = %v, want the follower on %s", got, f.nodes[2].UUID)
		}
	})

	t.Run("drain move", func(t *testing.T) {
		f := newFailoverFixture(t, "conflict-drain", 4)
		dep := f.multiNode(t, "conflict-drain")
		running := func() {
			insts, _ := f.st.InstancesForDeployment(dep.ID)
			for _, inst := range insts {
				if err := f.st.UpdateInstanceStatus(proto.InstanceStatus{UUID: inst.UUID, State: proto.InstRunning}); err != nil {
					t.Fatal(err)
				}
			}
		}
		f.settle(t, dep.ID, 2)
		running()
		if err := f.st.DB().Model(&store.Node{}).Where("id = ?", f.nodes[1].ID).Update("scheduling", store.NodeDraining).Error; err != nil {
			t.Fatal(err)
		}
		f.settle(t, dep.ID, 2)
		surges := f.c.failover.surges(dep.ID)
		if len(surges) != 1 {
			t.Fatalf("drain surges = %+v, want the replacement under way", surges)
		}
		running()
		deployment, _ := f.passOf(t, dep.ID)
		units, err := f.c.drainNamedUnits(t.Context(), deployment, deployment.units)
		if err != nil {
			t.Fatal(err)
		}
		match := planning.MatchUnits(units, deployment.insts, deployment.nodeUUIDs, deployment.dep.PlacementStrategy)
		edited := f.operatorPins(t, dep.ID)
		clearQueue(f.c)
		moved, err := f.c.completeDrainSurge(t.Context(), deployment, match)
		f.keptForTheNextPass(t, dep.ID, moved, err, edited, EventNodeDrainMoved, 0)
		f.reconcile(t, dep.ID)
		if got := failoverUnits(t, f.st, dep.ID); got[0][0] != surges[0].To.NodeUUID {
			t.Fatalf("units after the next pass = %v, want them on the replacement %+v", got, surges[0].To)
		}
	})
}

// The same for a PD deployment, whose units are its placement's roles.
//
//	go test ./internal/server/controller -count=1 -run '^TestAPDUnitMoveKeepsAnOperatorsConcurrentChange$'
func TestAPDUnitMoveKeepsAnOperatorsConcurrentChange(t *testing.T) {
	f := newPDFixture(t, "conflict-pd", twoPrefillOneDecode)
	spare := addPDSpare(t, f, "conflict-pd-n3")
	f.reconcile(t)
	f.reconcile(t)
	decode := f.nodes["n2"]
	f.hub.online[decode.UUID] = false
	if err := f.st.DB().Model(&store.Node{}).Where("id = ?", decode.ID).Updates(map[string]any{"state": store.NodeStateOffline, "last_seen_at": time.Now().Add(-11 * time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	dep, err := f.st.GetDeployment(f.dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	placed, err := planning.PDOf(dep.Placement)
	if err != nil {
		t.Fatal(err)
	}
	deployment, ok, err := f.ctrl.prepareUnits(dep, placed)
	if err != nil || !ok {
		t.Fatalf("prepare = %v %v", ok, err)
	}
	if deployment.insts, err = f.st.InstancesForDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	edited := `{"operator":"edit",` + dep.Placement[1:]
	if err := f.st.SetDeploymentPlacement(dep.ID, dep.Placement, edited, dep.NodeIDs, dep.NodeID); err != nil {
		t.Fatal(err)
	}
	clearQueue(f.ctrl)
	match := planning.MatchUnits(deployment.units, deployment.insts, deployment.nodeUUIDs, dep.PlacementStrategy)
	moved, err := f.ctrl.failoverNamedUnits(t.Context(), deployment, match)
	if err != nil || !moved || !pendingInQueue(f.ctrl, depKey(dep.ID)) {
		t.Fatalf("moved=%v err=%v, want the pass ended and the deployment queued", moved, err)
	}
	if got, _ := f.st.GetDeployment(dep.ID); got.Placement != edited {
		t.Fatalf("placement = %s, want the operator's kept: %s", got.Placement, edited)
	}
	if events := eventCodes(t, f.st, dep.ID, EventNodeReplaced); len(events) != 0 {
		t.Fatalf("NODE_REPLACED of a move that did not land: %v", events)
	}
	f.reconcile(t)
	got, err := f.st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	pd, err := planning.PDOf(got.Placement)
	if err != nil || pd == nil || pd.Units("decode")[0].NodeUUID != spare.UUID {
		t.Fatalf("placement after the next pass = %s err=%v, want decode on %s", got.Placement, err, spare.UUID)
	}
}
