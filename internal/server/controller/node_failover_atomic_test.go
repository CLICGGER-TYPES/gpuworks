package controller

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func rejectFailoverEvent(t *testing.T, st *store.Store, code string) func() {
	t.Helper()
	name := "reject_failover_" + code
	sql := "CREATE TRIGGER " + name + " BEFORE INSERT ON instance_events WHEN NEW.code = '" + code + "' BEGIN SELECT RAISE(ABORT, 'injected event write failure'); END;"
	if err := st.DB().Exec(sql).Error; err != nil {
		t.Fatalf("install trigger %s: %v", name, err)
	}
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		if err := st.DB().Exec("DROP TRIGGER IF EXISTS " + name).Error; err != nil {
			t.Fatalf("drop trigger %s: %v", name, err)
		}
	}
	t.Cleanup(drop)
	return drop
}

func pendingInQueue(c *Controller, key string) bool {
	c.q.mu.Lock()
	defer c.q.mu.Unlock()
	_, ok := c.q.pending[key]
	return ok
}

func clearQueue(c *Controller) {
	c.q.mu.Lock()
	defer c.q.mu.Unlock()
	clear(c.q.pending)
}

// Named-unit failover writes the placement change and NODE_REPLACED in one
// transaction, and revert writes the placement return and
// NODE_REPLACE_REVERTED in one transaction. When inserting the event fails,
// the placement stays unchanged so a restarted controller never observes a
// move without its event or a revert without its event.
func TestNodeFailoverMoveAndRevertRollBackWhenEventInsertFails(t *testing.T) {
	f := newFailoverFixture(t, "atomic-named", 3)
	dep := f.multiNode(t, "atomic-named")
	f.reconcile(t, dep.ID)
	f.reconcile(t, dep.ID)
	f.lose(t, f.nodes[1], 11*time.Minute)

	// Block NODE_REPLACED: write fails, error is propagated, deployment is requeued, and placement must NOT move off nodes[1].
	dropReplaced := rejectFailoverEvent(t, f.st, EventNodeReplaced)
	clearQueue(f.c)
	if err := f.c.reconcileDeployment(t.Context(), dep.ID); err == nil {
		t.Fatal("reconcileDeployment succeeded when NODE_REPLACED insert failed")
	}
	if !pendingInQueue(f.c, depKey(dep.ID)) {
		t.Fatal("deployment not requeued after transient NODE_REPLACED write failure")
	}
	if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[1].UUID {
		t.Fatalf("placement moved to %v when NODE_REPLACED insert failed, want still on %s", got, f.nodes[1].UUID)
	}
	if evs := eventCodes(t, f.st, dep.ID, EventNodeReplaced); len(evs) != 0 {
		t.Fatalf("NODE_REPLACED events = %v after rollback", evs)
	}
	if moves := f.c.failover.get(dep.ID); len(moves) != 0 {
		t.Fatalf("in-memory moves = %+v after failed write, want none", moves)
	}

	// Allow NODE_REPLACED: move + event commit atomically, and a restarted
	// controller reads the move back cleanly.
	dropReplaced()
	f.reconcile(t, dep.ID)
	if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[2].UUID {
		t.Fatalf("placement = %v after dropping trigger, want rank 1 on %s", got, f.nodes[2].UUID)
	}
	if evs := eventCodes(t, f.st, dep.ID, EventNodeReplaced); len(evs) != 1 {
		t.Fatalf("NODE_REPLACED events = %v, want 1", evs)
	}

	// New controller term, original node returns, block NODE_REPLACE_REVERTED:
	// write fails, error is propagated, deployment is requeued, placement stays on nodes[2] and the move stays kept for retry.
	f.restartController()
	f.restore(t, f.nodes[1])
	dropReverted := rejectFailoverEvent(t, f.st, EventNodeReplaceReverted)
	clearQueue(f.c)
	if err := f.c.reconcileDeployment(t.Context(), dep.ID); err == nil {
		t.Fatal("reconcileDeployment succeeded when NODE_REPLACE_REVERTED insert failed")
	}
	if !pendingInQueue(f.c, depKey(dep.ID)) {
		t.Fatal("deployment not requeued after transient NODE_REPLACE_REVERTED write failure")
	}
	if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[2].UUID {
		t.Fatalf("placement reverted to %v when NODE_REPLACE_REVERTED insert failed, want still on %s", got, f.nodes[2].UUID)
	}
	if evs := eventCodes(t, f.st, dep.ID, EventNodeReplaceReverted); len(evs) != 0 {
		t.Fatalf("NODE_REPLACE_REVERTED events = %v after rollback", evs)
	}

	// Allow NODE_REPLACE_REVERTED: revert + event commit atomically, and a
	// subsequent restart reads back the returned move.
	dropReverted()
	f.reconcile(t, dep.ID)
	if got := failoverUnits(t, f.st, dep.ID); got[0][1] != f.nodes[1].UUID {
		t.Fatalf("placement = %v after dropping revert trigger, want back on %s", got, f.nodes[1].UUID)
	}
	if evs := eventCodes(t, f.st, dep.ID, EventNodeReplaceReverted); len(evs) != 1 {
		t.Fatalf("NODE_REPLACE_REVERTED events = %v, want 1", evs)
	}
	f.restartController()
	f.reconcile(t, dep.ID)
	moves := f.c.failover.get(dep.ID)
	if len(moves) != 1 || !moves[0].returned || moves[0].From != f.nodes[1].UUID {
		t.Fatalf("fresh term restored moves = %+v, want returned move on %s", moves, f.nodes[1].UUID)
	}
}

// Pool-replica failover retires the lost replica and writes NODE_REPLACED in
// one transaction: when inserting NODE_REPLACED fails, the replica stays
// running (not retired) and no event is written.
func TestPoolFailoverRollsBackWhenNodeReplacedInsertFails(t *testing.T) {
	f := newFailoverFixture(t, "atomic-pool", 2)
	dep, err := createTestDeploymentWithRequirements(t, f.st, &store.Deployment{
		ModelID: f.model.ID, NodeID: f.nodes[0].ID, Name: "atomic-pool", ServedName: "atomic-pool",
		Engine: "vllm", Replicas: 1, State: store.DeployActive,
		NodeReplaceAfterSec: 600,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateInstance(&store.Instance{
		UUID: "pool-lost", DeploymentID: dep.ID, NodeID: f.nodes[0].ID,
		State: proto.InstRunning, APIPort: 31000, GPUIndexes: `[0]`,
	}); err != nil {
		t.Fatal(err)
	}
	f.lose(t, f.nodes[0], 11*time.Minute)

	drop := rejectFailoverEvent(t, f.st, EventNodeReplaced)
	clearQueue(f.c)
	if err := f.c.reconcileDeployment(t.Context(), dep.ID); err == nil {
		t.Fatal("reconcileDeployment succeeded when pool NODE_REPLACED insert failed")
	}
	if !pendingInQueue(f.c, depKey(dep.ID)) {
		t.Fatal("deployment not requeued after transient pool NODE_REPLACED write failure")
	}
	if in, _ := f.st.InstanceByUUID("pool-lost"); in.State != proto.InstRunning {
		t.Fatalf("pool-lost state = %q after rollback, want running", in.State)
	}
	if evs := eventCodes(t, f.st, dep.ID, EventNodeReplaced); len(evs) != 0 {
		t.Fatalf("NODE_REPLACED events = %v after rollback", evs)
	}

	drop()
	if err := f.c.reconcileDeployment(t.Context(), dep.ID); err != nil {
		t.Fatalf("reconcileDeployment after dropping trigger: %v", err)
	}
	if in, _ := f.st.InstanceByUUID("pool-lost"); in.State != proto.InstRemoving {
		t.Fatalf("pool-lost state = %q after commit, want removing", in.State)
	}
	if evs := eventCodes(t, f.st, dep.ID, EventNodeReplaced); len(evs) != 1 {
		t.Fatalf("NODE_REPLACED events = %v, want 1", evs)
	}
}

// When instance_events cannot be read during restoreFailovers, the controller
// surfaces the error instead of marking the deployment restored with an empty
// move history and making a wrong failover decision.
func TestRestoreFailoversReturnsErrorWhenEventsCannotBeRead(t *testing.T) {
	f := newFailoverFixture(t, "restore-err", 3)
	dep := movedOff(t, f, "restore-err")
	f.restartController()
	if err := f.st.DB().Migrator().DropTable(&store.InstanceEvent{}); err != nil {
		t.Fatal(err)
	}
	clearQueue(f.c)
	if err := f.c.restoreFailovers(dep, &unitDeployment{}, nil); err == nil {
		t.Fatal("restoreFailovers succeeded with missing instance_events table; want error")
	}
	if !pendingInQueue(f.c, depKey(dep.ID)) {
		t.Fatal("deployment not requeued after transient restoreFailovers read failure")
	}
	if f.c.failover.restored[dep.ID] {
		t.Fatal("deployment marked restored after failed read")
	}
}
