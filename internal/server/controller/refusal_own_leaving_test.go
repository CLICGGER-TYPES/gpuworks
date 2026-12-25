package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// One card per node, two pool replicas: a rolling restart drains one, and
// its replacement fits only on the card the drained instance still holds.
// Waiting for the deployment's own instance to leave is the roll going as
// planned, not a refusal: no DEPLOYMENT_UNSCHEDULABLE is written while it
// drains or is being removed, and once it is gone the replacement is placed
// on its card (GWKS-881).
func TestRollingRestartWaitingForItsOwnDrainedCardIsNotARefusal(t *testing.T) {
	t.Run("only the platform card", func(t *testing.T) {
		testRollingRestartWaitingForItsOwnCard(t, false)
	})
	t.Run("with an outside workload on the second card", func(t *testing.T) {
		testRollingRestartWaitingForItsOwnCard(t, true)
	})
}

func testRollingRestartWaitingForItsOwnCard(t *testing.T, mixed bool) {
	t.Helper()
	cards := 1
	if mixed {
		cards++
	}
	st, hub, nodes, model := poolFixture(t, "roll_own_card", 2, cards)
	if mixed {
		for _, node := range nodes {
			holdCard(t, st, node, 1)
		}
	}
	dep := poolDeployment(t, st, model, nodes[0].ID, 2, store.PlacementSpread, nil)
	c := New(st, hub, nil)
	c.Configure(WithInstanceViews(fakeDrainProbe{}, nil))
	reconcile := func() []store.Instance {
		t.Helper()
		if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
			t.Fatal(err)
		}
		insts, err := st.InstancesForDeployment(dep.ID)
		if err != nil {
			t.Fatal(err)
		}
		return insts
	}
	insts := reconcile()
	if len(insts) != 2 || insts[0].NodeID == insts[1].NodeID {
		t.Fatalf("instances = %+v, want one on each node", insts)
	}
	for _, inst := range insts {
		_ = st.SetInstanceState(inst.UUID, proto.InstRunning, "")
		if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", inst.UUID).Update("created_at", time.Now().UTC().Add(-time.Hour)).Error; err != nil {
			t.Fatal(err)
		}
	}
	since := time.Now().UTC().Add(-time.Second)
	if err := st.RequestRollingRestart(dep.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	refused := func(stage string) {
		t.Helper()
		if found, err := st.HasDeploymentEventSince(dep.ID, store.EventDeploymentUnschedulable, since); err != nil || found {
			last, _, _ := st.LatestScheduleEvent(dep.ID)
			t.Fatalf("%s: DEPLOYMENT_UNSCHEDULABLE written (%v): %s", stage, err, last.Data)
		}
	}
	var drained store.Instance
	for _, inst := range reconcile() {
		if inst.State == proto.InstDraining {
			drained = inst
		}
	}
	if drained.UUID == "" {
		t.Fatal("the roll drained no replica")
	}
	refused("first pass, the replica just drained")
	for i := 0; i < 3; i++ {
		reconcile()
		refused("while the replica drains")
	}
	c.drainClocks.startedAt(dep.ID, drained.UUID, time.Now().Add(-drainMax))
	if got := statesOf(reconcile()); got[proto.InstRemoving] != 1 {
		t.Fatalf("the drained replica was not retired: %v", got)
	}
	reconcile()
	refused("while the replica is being removed")
	// The agent confirmed the container gone: the replacement takes its card.
	if err := st.DeleteInstance(drained.UUID); err != nil {
		t.Fatal(err)
	}
	c.pool.forget(dep.ID)
	var replacement *store.Instance
	for _, inst := range reconcile() {
		if inst.State == proto.InstPending {
			replacement = &inst
		}
	}
	if replacement == nil || replacement.NodeID != drained.NodeID {
		t.Fatalf("replacement = %+v, want one pending on node %d", replacement, drained.NodeID)
	}
	refused("after the replacement was placed")
}

// The deployment's own leaving instance only stands in for a refusal it
// explains: with none leaving, a replica that fits nowhere is still
// recorded as DEPLOYMENT_UNSCHEDULABLE.
func TestAPoolReplicaThatFitsNowhereIsStillARefusal(t *testing.T) {
	st, hub, nodes, model := poolFixture(t, "roll_own_card_none", 2, 1)
	dep := poolDeployment(t, st, model, nodes[0].ID, 3, store.PlacementSpread, nil)
	c := New(st, hub, nil)
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	last, found, err := st.LatestScheduleEvent(dep.ID)
	if err != nil || !found || last.Code != store.EventDeploymentUnschedulable {
		t.Fatalf("latest schedule event = %+v %v %v, want DEPLOYMENT_UNSCHEDULABLE", last, found, err)
	}
}

// The deployment's leaving instance stands in for a refusal only when it
// explains it: the refusal is for want of cards (scheduler.CardsTaken) on
// the very node the leaving instance holds cards on. Every case has one
// replica draining on its node and one running on the other; a refusal on
// the other node, or one for a reason a leaving instance would not lift, is
// still recorded. The rank form of a refusal (a multi-node unit's rank
// refused on its node) is held to the same rule as a pool's closest
// candidates.
func TestOnlyARefusalItsOwnLeavingInstanceExplainsIsNotRecorded(t *testing.T) {
	cardsTaken := scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}
	notCards := scheduler.Reason{Code: scheduler.ReasonInsufficientDisk}
	lowBudget := scheduler.Reason{Code: scheduler.ReasonGPUUtilizationTooLow}
	foreignOnly := scheduler.Reason{Code: scheduler.ReasonGPUsHeldOutsidePlatform}
	poolRefusal := func(node *store.Node, refusal scheduler.Reason) scheduler.Reason {
		return scheduler.Reason{Code: scheduler.ReasonPoolNoFit, Params: map[string]any{
			"closest": []map[string]any{{"node": node.UUID, "name": node.DisplayName(), "reason": refusal}},
		}}
	}
	for i, tc := range []struct {
		name     string
		refusal  func(leaving, other *store.Node) (scheduler.Reason, *rankPlace)
		recorded bool
	}{
		{"pool, cards taken on the leaving instance's node", func(leaving, _ *store.Node) (scheduler.Reason, *rankPlace) {
			return poolRefusal(leaving, cardsTaken), nil
		}, false},
		{"pool, cards taken only on the other node", func(_, other *store.Node) (scheduler.Reason, *rankPlace) {
			return poolRefusal(other, cardsTaken), nil
		}, true},
		{"pool, the leaving instance's node refused for another reason", func(leaving, _ *store.Node) (scheduler.Reason, *rankPlace) {
			return poolRefusal(leaving, notCards), nil
		}, true},
		{"pool, returning the old cards cannot raise their utilization budget", func(leaving, _ *store.Node) (scheduler.Reason, *rankPlace) {
			return poolRefusal(leaving, lowBudget), nil
		}, true},
		{"rank, returning the old cards cannot raise their utilization budget", func(leaving, _ *store.Node) (scheduler.Reason, *rankPlace) {
			return lowBudget, &rankPlace{Rank: 1, Node: leaving}
		}, true},
		{"pool, outside processes alone withhold the cards", func(leaving, _ *store.Node) (scheduler.Reason, *rankPlace) {
			return poolRefusal(leaving, foreignOnly), nil
		}, true},
		{"rank, cards taken on the leaving instance's node", func(leaving, _ *store.Node) (scheduler.Reason, *rankPlace) {
			return cardsTaken, &rankPlace{Rank: 1, Node: leaving}
		}, false},
		{"rank, cards taken on the other node", func(_, other *store.Node) (scheduler.Reason, *rankPlace) {
			return cardsTaken, &rankPlace{Rank: 1, Node: other}
		}, true},
		{"rank, the leaving instance's node refused for another reason", func(leaving, _ *store.Node) (scheduler.Reason, *rankPlace) {
			return notCards, &rankPlace{Rank: 1, Node: leaving}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, hub, nodes, model := poolFixture(t, fmt.Sprintf("own_leaving_%d", i), 2, 1)
			dep := poolDeployment(t, st, model, nodes[0].ID, 2, store.PlacementSpread, nil)
			c := New(st, hub, nil)
			if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
				t.Fatal(err)
			}
			insts, err := st.InstancesForDeployment(dep.ID)
			if err != nil || len(insts) != 2 || insts[0].NodeID == insts[1].NodeID {
				t.Fatalf("instances = %+v %v, want one on each node", insts, err)
			}
			if err := st.SetInstanceState(insts[0].UUID, proto.InstDraining, ""); err != nil {
				t.Fatal(err)
			}
			if err := st.SetInstanceState(insts[1].UUID, proto.InstRunning, ""); err != nil {
				t.Fatal(err)
			}
			leaving, other := nodes[0], nodes[1]
			if insts[0].NodeID != leaving.ID {
				leaving, other = other, leaving
			}
			since := time.Now().UTC().Add(-time.Second)
			reason, at := tc.refusal(leaving, other)
			c.recordRefusalAs(dep, reason, nil, at, nil)
			found, err := st.HasDeploymentEventSince(dep.ID, store.EventDeploymentUnschedulable, since)
			if err != nil {
				t.Fatal(err)
			}
			if found != tc.recorded {
				t.Fatalf("DEPLOYMENT_UNSCHEDULABLE recorded = %v, want %v", found, tc.recorded)
			}
		})
	}
}
