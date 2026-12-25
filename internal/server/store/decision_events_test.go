package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// rejectEventCode installs a SQLite BEFORE INSERT trigger on instance_events
// that aborts any insert carrying code, returning a cleanup that drops it.
func rejectEventCode(t *testing.T, st *Store, code string) func() {
	t.Helper()
	name := "reject_event_" + code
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

func decisionEventFixture(t *testing.T) (*Store, *Node, *Deployment) {
	t.Helper()
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("dec-node", HashToken("tok"), "dec-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{
		ModelID: 1, NodeID: node.ID, Name: "dec-dep", ServedName: "dec-dep",
		Engine: "vllm", Sleepable: true, Replicas: 2, State: DeployActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, uuid := range []string{"dec-a", "dec-b"} {
		raw, _ := json.Marshal(proto.InstanceDesiredState{UUID: uuid, DesiredState: "running", Sleepable: true})
		if _, err := st.CreateInstance(&Instance{
			UUID: uuid, DeploymentID: dep.ID, NodeID: node.ID,
			State: proto.InstRunning, DesiredStateJSON: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return st, node, dep
}

func TestWriteSleepOrderAtomicity(t *testing.T) {
	st, _, dep := decisionEventFixture(t)

	// Deployment-wide sleep rolls back when SLEEP_ORDERED cannot be inserted.
	dropSleepOrdered := rejectEventCode(t, st, EventSleepOrdered)
	err := st.WriteSleepOrder(dep, nil, 1, proto.SleepModeWait, true, EventRecord{
		Code:   EventSleepOrdered,
		Params: map[string]any{"level": 1, "mode": proto.SleepModeWait, "scope": "deployment", "wake_on_request": false},
	})
	if err == nil {
		t.Fatal("WriteSleepOrder succeeded when SLEEP_ORDERED insert failed")
	}
	if got, _ := st.GetDeployment(dep.ID); got.DesiredSleep != 0 {
		t.Fatalf("deployment desired_sleep = %d after rollback, want 0", got.DesiredSleep)
	}
	for _, uuid := range []string{"dec-a", "dec-b"} {
		if intent, _ := sleepIntentOf(t, st, uuid); intent != 0 {
			t.Fatalf("%s sleep intent = %d after rollback, want 0", uuid, intent)
		}
		if in, _ := st.InstanceByUUID(uuid); in.SleepHeld {
			t.Fatalf("%s sleep_held = true after rollback", uuid)
		}
	}
	if rows, _ := st.DeploymentEventsByCode(dep.ID, []string{EventSleepOrdered}, 10); len(rows) != 0 {
		t.Fatalf("SLEEP_ORDERED rows = %v after rollback, want none", rows)
	}

	// Once writable, both deployment sleep and SLEEP_ORDERED commit together.
	dropSleepOrdered()
	if err := st.WriteSleepOrder(dep, nil, 2, proto.SleepModeWait, true, EventRecord{
		Code:   EventSleepOrdered,
		Params: map[string]any{"level": 2, "mode": proto.SleepModeWait, "scope": "deployment", "wake_on_request": false},
	}); err != nil {
		t.Fatalf("WriteSleepOrder after dropping trigger: %v", err)
	}
	if got, _ := st.GetDeployment(dep.ID); got.DesiredSleep != 2 {
		t.Fatalf("deployment desired_sleep = %d, want 2", got.DesiredSleep)
	}
	if rows, err := st.DeploymentEventsByCode(dep.ID, []string{EventSleepOrdered}, 10); err != nil || len(rows) != 1 || rows[0].Kind != EventKindLifecycle {
		t.Fatalf("SLEEP_ORDERED rows = %+v err=%v", rows, err)
	}

	// Reset awake and test instance-scoped AUTO_SLEEP & YIELDED_FOR_WAKE rollback.
	if err := st.OrderDeploymentSleep(dep.ID, 0, ""); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{EventAutoSleep, EventYieldedForWake} {
		drop := rejectEventCode(t, st, code)
		err := st.WriteSleepOrder(dep, []string{"dec-a"}, 1, proto.SleepModeWait, false, EventRecord{
			Kind:   EventKindAutomation,
			Code:   code,
			Params: map[string]any{"trigger": "preempt", "instances": []string{"dec-a"}, "level": 1},
		})
		if err == nil {
			t.Fatalf("WriteSleepOrder(%s) succeeded when event insert failed", code)
		}
		if intent, _ := sleepIntentOf(t, st, "dec-a"); intent != 0 {
			t.Fatalf("dec-a sleep intent = %d after %s rollback, want 0", intent, code)
		}
		if rows, _ := st.DeploymentEventsByCode(dep.ID, []string{code}, 10); len(rows) != 0 {
			t.Fatalf("%s rows = %v after rollback, want none", code, rows)
		}
		drop()
	}
}

func TestRetireInstancesWithEventsAtomicity(t *testing.T) {
	st, node, dep := decisionEventFixture(t)
	ev := EventRecord{
		Kind:   EventKindAutomation,
		Code:   EventNodeReplaced,
		Params: map[string]any{"from": node.DisplayName(), "instances": []string{"dec-a"}, EventParamNodeUUIDs: []string{node.UUID}},
	}

	drop := rejectEventCode(t, st, EventNodeReplaced)
	if err := st.RetireInstancesWithEvents(dep, []string{"dec-a"}, "node lost", []EventRecord{ev}); err == nil {
		t.Fatal("RetireInstancesWithEvents succeeded when NODE_REPLACED insert failed")
	}
	if in, _ := st.InstanceByUUID("dec-a"); in.State != proto.InstRunning {
		t.Fatalf("dec-a state = %q after rollback, want running", in.State)
	}
	if rows, _ := st.DeploymentEventsByCode(dep.ID, NodeFailoverEventCodes(), 10); len(rows) != 0 {
		t.Fatalf("NODE_REPLACED rows = %v after rollback, want none", rows)
	}

	drop()
	if err := st.RetireInstancesWithEvents(dep, []string{"dec-a"}, "node lost", []EventRecord{ev}); err != nil {
		t.Fatalf("RetireInstancesWithEvents after dropping trigger: %v", err)
	}
	if in, _ := st.InstanceByUUID("dec-a"); in.State != proto.InstRemoving {
		t.Fatalf("dec-a state = %q, want removing", in.State)
	}
	if rows, err := st.DeploymentEventsByCode(dep.ID, NodeFailoverEventCodes(), 10); err != nil || len(rows) != 1 || rows[0].Code != EventNodeReplaced {
		t.Fatalf("NODE_REPLACED rows = %+v err=%v", rows, err)
	}
}

func TestScheduleDeploymentPlacementEventsAtomicity(t *testing.T) {
	st, node, dep := decisionEventFixture(t)
	node2, err := st.RegisterNode("dec-node-2", HashToken("tok2"), "dec-node-2")
	if err != nil {
		t.Fatal(err)
	}
	origPlacement := dep.Placement
	origNodeID := dep.NodeID

	// ReplicaUnits rollback when NODE_REPLACED fails.
	dropReplaced := rejectEventCode(t, st, EventNodeReplaced)
	patch := ReplicaUnitsPatch{From: origPlacement, Placement: `{"units":[{"node_uuid":"dec-node-2"}]}`, NodeIDs: "[2]", NodeID: node2.ID, Replicas: 1}
	replaceEv := EventRecord{
		Kind:   EventKindAutomation,
		Code:   EventNodeReplaced,
		Params: map[string]any{"from": node.UUID, "to": node2.UUID, "unit": 1, "rank": 0, EventParamNodeUUIDs: []string{node.UUID, node2.UUID}},
	}
	if err := st.ScheduleDeploymentReplicaUnits(context.Background(), dep.ID, patch, replaceEv); err == nil {
		t.Fatal("ScheduleDeploymentReplicaUnits succeeded when NODE_REPLACED insert failed")
	}
	if got, _ := st.GetDeployment(dep.ID); got.Placement != origPlacement || got.NodeID != origNodeID {
		t.Fatalf("deployment mutated after rollback: placement=%q nodeID=%d", got.Placement, got.NodeID)
	}
	if rows, _ := st.DeploymentEventsByCode(dep.ID, NodeFailoverEventCodes(), 10); len(rows) != 0 {
		t.Fatalf("events written after rollback: %+v", rows)
	}

	// Commit succeeds and writes both placement and NODE_REPLACED.
	dropReplaced()
	if err := st.ScheduleDeploymentReplicaUnits(context.Background(), dep.ID, patch, replaceEv); err != nil {
		t.Fatalf("ScheduleDeploymentReplicaUnits: %v", err)
	}
	if got, _ := st.GetDeployment(dep.ID); got.Placement != patch.Placement || got.NodeID != node2.ID {
		t.Fatalf("deployment not updated: placement=%q nodeID=%d", got.Placement, got.NodeID)
	}

	// PD placement revert rollback when NODE_REPLACE_REVERTED fails.
	dropReverted := rejectEventCode(t, st, EventNodeReplaceReverted)
	revertEv := EventRecord{
		Kind:   EventKindAutomation,
		Code:   EventNodeReplaceReverted,
		Params: map[string]any{"from": node2.UUID, "to": node.UUID, "unit": 1, "rank": 0, EventParamNodeUUIDs: []string{node2.UUID, node.UUID}},
	}
	if err := st.ScheduleDeploymentPlacement(context.Background(), dep.ID, patch.Placement, `{"pd":{"mode":"vllm-nixl"}}`, "[1]", node.ID, revertEv); err == nil {
		t.Fatal("ScheduleDeploymentPlacement succeeded when NODE_REPLACE_REVERTED insert failed")
	}
	if got, _ := st.GetDeployment(dep.ID); got.Placement != patch.Placement || got.NodeID != node2.ID {
		t.Fatalf("PD placement mutated after rollback: placement=%q nodeID=%d", got.Placement, got.NodeID)
	}

	dropReverted()
	if err := st.ScheduleDeploymentPlacement(context.Background(), dep.ID, patch.Placement, `{"pd":{"mode":"vllm-nixl"}}`, "[1]", node.ID, revertEv); err != nil {
		t.Fatalf("ScheduleDeploymentPlacement: %v", err)
	}
	got, _ := st.GetDeployment(dep.ID)
	rows, err := st.DeploymentEventsByCode(dep.ID, NodeFailoverEventCodes(), 10)
	if err != nil || len(rows) != 2 || rows[0].Code != EventNodeReplaceReverted {
		t.Fatalf("failover events = %+v err=%v", rows, err)
	}
	if got.UpdatedAt.After(rows[0].CreatedAt) {
		t.Fatalf("deployment updated_at %v is after NODE_REPLACE_REVERTED created_at %v; restoreFailovers would ignore it", got.UpdatedAt, rows[0].CreatedAt)
	}
}

func TestRecordPDVerificationErrorPropagationAndReadback(t *testing.T) {
	st, _, _ := decisionEventFixture(t)

	if err := st.RecordPDVerification("missing-uuid", "pd", EventPDHandoffVerified, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RecordPDVerification(missing) = %v, want ErrNotFound", err)
	}

	drop := rejectEventCode(t, st, EventPDHandoffVerified)
	if err := st.RecordPDVerification("dec-a", "pd", EventPDHandoffVerified, map[string]any{"transport": "rdma"}); err == nil {
		t.Fatal("RecordPDVerification succeeded when event insert failed")
	}
	if ok, err := st.HasInstanceEvent("dec-a", PDVerifyEventCodes()); err != nil || ok {
		t.Fatalf("HasInstanceEvent after failed write = (%v, %v), want (false, nil)", ok, err)
	}

	drop()
	if err := st.RecordPDVerification("dec-a", "pd", EventPDHandoffVerified, map[string]any{"transport": "rdma"}); err != nil {
		t.Fatalf("RecordPDVerification: %v", err)
	}
	if ok, err := st.HasInstanceEvent("dec-a", PDVerifyEventCodes()); err != nil || !ok {
		t.Fatalf("HasInstanceEvent after commit = (%v, %v), want (true, nil)", ok, err)
	}
	if !slices.Contains(DecisionEventCodes(), EventPDHandoffVerified) {
		t.Fatal("EventPDHandoffVerified missing from DecisionEventCodes")
	}
}
