package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The ranks the server counts as returned work are those of the moves the
// controller keeps, of every deployment, each on the node it was moved off:
// an undone move goes back there, and one not undone yet may. A forgotten
// move is not, and nothing is answered while the controller does not run;
// when its run ends, what it kept is dropped (GWKS-651).
func TestReturnedRanksAreTheKeptMovesWhileTheControllerRuns(t *testing.T) {
	c := New(nil, &distributedTestHub{online: map[string]bool{}}, nil)
	unit := planning.PDUnit{NodeUUID: "home", Followers: []planning.PDRank{{NodeUUID: "b"}}}
	keep := func() {
		c.failover.set(7, []failoverMove{
			{Unit: 0, Rank: 1, From: "b", To: "spare", unitAfter: unit, returned: true},
			{Unit: 1, Rank: 0, From: "c", To: "spare", unitAfter: unit},
		})
		c.failover.set(8, []failoverMove{{Unit: 0, Rank: 0, From: "home", To: "spare", unitAfter: unit, returned: true}})
	}
	sorted := func() string {
		got := c.Retries().ReturnedRanks()
		sort.Slice(got, func(i, j int) bool {
			if got[i].DeploymentID != got[j].DeploymentID {
				return got[i].DeploymentID < got[j].DeploymentID
			}
			return got[i].NodeUUID < got[j].NodeUUID
		})
		return fmt.Sprint(got)
	}
	keep()
	if got := c.Retries().ReturnedRanks(); len(got) != 0 {
		t.Fatalf("returned ranks of a controller that does not run = %+v", got)
	}
	end := c.failover.lead()
	want := fmt.Sprint([]store.ReturnedRank{{DeploymentID: 7, NodeUUID: "b"}, {DeploymentID: 7, NodeUUID: "c"}, {DeploymentID: 8, NodeUUID: "home"}})
	if got := sorted(); got != want {
		t.Fatalf("returned ranks = %s, want %s", got, want)
	}
	c.failover.forgetMoves(8)
	c.failover.forgetStopped(7)
	if got := sorted(); got != fmt.Sprint([]store.ReturnedRank{{DeploymentID: 7, NodeUUID: "c"}}) {
		t.Fatalf("returned ranks after the undone moves were forgotten = %s", got)
	}

	// The run ends: nothing is answered, and nothing it kept is left for
	// the next run, which reads the moves back from the events.
	keep()
	c.failover.mu.Lock()
	c.failover.restored = map[uint]bool{7: true, 8: true}
	c.failover.mu.Unlock()
	end()
	if got := c.Retries().ReturnedRanks(); len(got) != 0 {
		t.Fatalf("returned ranks after the run ended = %+v", got)
	}
	defer c.failover.lead()()
	if got := c.Retries().ReturnedRanks(); len(got) != 0 {
		t.Fatalf("returned ranks of the next run = %+v", got)
	}
	c.failover.mu.Lock()
	restored := len(c.failover.restored)
	c.failover.mu.Unlock()
	if restored != 0 {
		t.Fatalf("the next run starts with %d deployments read back already", restored)
	}
}

// workOf is node's work as the server counts it, with the controller's
// moves as the returned ranks (store.RecoveryRule.Returned).
func (f *failoverFixture) workOf(t *testing.T, node *store.Node) store.NodeWork {
	t.Helper()
	recovery := store.NewRecoveryCounts(store.RecoveryRule{Count: planning.RecoverableByNode, Attempts: f.c.Retries().MaxAttempts, Returned: f.c.Retries().ReturnedRanks}, time.Hour)
	work, err := f.st.NodeFleetWork(context.Background(), recovery)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range work {
		if w.ID == node.ID {
			return w
		}
	}
	t.Fatalf("no work read for node %s", node.UUID)
	return store.NodeWork{}
}

// A lost node whose rank moved keeps its work from the loss until the rank
// runs on it again, when it comes back before the move ran: on its return
// its retired rows are confirmed stopped and dropped before the move is
// undone, and its place is not given up in between (GWKS-651).
func TestALostNodeKeepsItsWorkUntilItsMovedRankIsBack(t *testing.T) {
	f := newFailoverFixture(t, "failover-keeps-work", 3)
	t.Cleanup(f.c.failover.lead()) // as Run does
	dep := f.multiNode(t, "failover-keeps-work")
	f.reconcile(t, dep.ID)
	f.reconcile(t, dep.ID)
	home := f.nodes[1]
	// The replica runs: once its node is lost its generation fails, and the
	// node's row is retired while the node cannot confirm it.
	insts, _ := f.st.InstancesForDeployment(dep.ID)
	if len(insts) != 2 {
		t.Fatalf("initial generation = %+v", insts)
	}
	for _, inst := range insts {
		if err := f.st.UpdateInstanceStatus(proto.InstanceStatus{UUID: inst.UUID, State: proto.InstRunning}); err != nil {
			t.Fatal(err)
		}
	}
	var steps []string
	sample := func(step string) {
		t.Helper()
		insts, _ := f.st.InstancesForDeployment(dep.ID)
		var states []string
		for _, inst := range insts {
			if inst.NodeID == home.ID {
				states = append(states, string(inst.State))
			}
		}
		w := f.workOf(t, home)
		steps = append(steps, fmt.Sprintf("%s: rows %v, active %d, recoverable %d", step, states, w.ActiveInstances, w.RecoverableInstances))
		if !w.Working() {
			t.Fatalf("node %s reads no work %+v at %q; steps so far:\n%s", home.UUID, w, step, strings.Join(steps, "\n"))
		}
	}
	sample("running")
	f.lose(t, home, 11*time.Minute)
	// The online lead node confirms what it is asked to stop, as its agent
	// would; the lost node's rows wait for it.
	for i := 0; i < 5; i++ {
		f.reconcile(t, dep.ID)
		sample(fmt.Sprintf("lost, pass %d", i+1))
		f.confirmStopped(t, dep.ID)
		f.at = f.at.Add(5 * time.Second)
	}
	if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[2].UUID {
		t.Fatalf("not moved: %v", got)
	}
	f.restore(t, home)
	sample("back")
	for i := 0; i < 8; i++ {
		f.reconcile(t, dep.ID)
		sample(fmt.Sprintf("back, pass %d", i+1))
		f.confirmStopped(t, dep.ID)
		sample(fmt.Sprintf("back, pass %d, removals confirmed", i+1))
		f.at = f.at.Add(5 * time.Second)
	}
	if got := failoverUnits(t, f.st, dep.ID); got[0][1] != home.UUID {
		t.Fatalf("rank not taken back: %v\n%s", got, strings.Join(steps, "\n"))
	}
	insts, _ = f.st.InstancesForDeployment(dep.ID)
	launched := false
	for _, inst := range insts {
		if inst.NodeID == home.ID && planning.InstanceActive(inst.State) {
			launched = true
		}
	}
	if !launched {
		t.Fatalf("the rank was not launched on its node again: %+v\n%s", insts, strings.Join(steps, "\n"))
	}
	t.Logf("steps:\n%s", strings.Join(steps, "\n"))
}
