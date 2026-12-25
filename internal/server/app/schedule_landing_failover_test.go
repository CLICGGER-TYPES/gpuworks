package app

import (
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// GWKS-1041 end-to-end regression against the real store and automationAdapter:
// Term 1 runs a scheduled sleep while replica b's wake is in flight, sleeps
// replica a with a transactional AUTO_SLEEP, and loses leadership. Term 2
// starts with a fresh Evaluator and fresh lifecycle.Orders, reconstructs that
// replica b is still owed the occurrence, waits while b is still waking, and
// sleeps b (with a second transactional AUTO_SLEEP) once b's wake lands.
// A subsequent failover after both replicas slept (even if an operator wakes b)
// does not re-sleep b, and a whole-deployment completed sleep followed by a
// manual wake and failover also does not re-sleep.
func TestScheduledSleepHeldBackReplicaSleepsAfterFailover(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "schedule-landing-failover-gwks-1041"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	node, err := st.RegisterNode("sched-node", store.HashToken("t"), "sched-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus(node.UUID, proto.NodeStatus{
		GPUs: []proto.GPUInfo{
			{Index: 0, UUID: "GPU-0", Name: "L40S", MemoryTotalBytes: 48 << 30, Healthy: true},
			{Index: 1, UUID: "GPU-1", Name: "L40S", MemoryTotalBytes: 48 << 30, Healthy: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{
		ModelID: 1, NodeID: node.ID, Name: "sched-dep", ServedName: "sched-dep",
		Engine: "vllm", Sleepable: true, State: store.DeployActive, Replicas: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	createInst := func(depID uint, uuid string, gpu int, sleepLevel int) {
		t.Helper()
		raw, _ := json.Marshal(proto.InstanceDesiredState{
			UUID: uuid, Engine: "vllm", DesiredState: "running", Sleepable: true, DesiredSleep: 0, GPUIndexes: []int{gpu},
		})
		if _, err := st.CreateInstance(&store.Instance{
			UUID: uuid, DeploymentID: depID, NodeID: node.ID, State: proto.InstRunning,
			SleepLevel: sleepLevel, GPUIndexes: "[" + string(rune('0'+gpu)) + "]", DesiredStateJSON: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// inst-a is awake; inst-b is waking (DesiredSleep=0, reported SleepLevel=2).
	createInst(dep.ID, "inst-a", 0, 0)
	createInst(dep.ID, "inst-b", 1, 2)
	// Record inst-b's recent wake order on the timeline so both terms see it within WakeLandingLimit.
	if err := st.DB().Create(&store.InstanceEvent{
		DeploymentID: dep.ID, Kind: store.EventKindLifecycle,
		Code: store.EventWakeOrdered, Data: `{"instances":["inst-b"]}`, CreatedAt: time.Now().UTC().Add(-10 * time.Second),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Schedule an occurrence 2 minutes ago in UTC so it is immediately due and
	// well within DefaultCatchUp (12h) using the evaluator's real clock.
	occ := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Minute)
	prev := occ.Add(-time.Hour)
	sc := &store.LifecycleSchedule{
		DeploymentID: dep.ID, Action: store.ScheduleActionSleep,
		Weekdays: automation.AllWeekdays, Minute: occ.Hour()*60 + occ.Minute(), Timezone: "UTC",
		SleepLevel: 2, Enabled: true,
	}
	if err := st.CreateLifecycleSchedule(sc); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.LifecycleSchedule{}).Where("id = ?", sc.ID).Update("last_fired_at", prev).Error; err != nil {
		t.Fatal(err)
	}

	newTerm := func() *automation.Evaluator {
		adapter := &automationAdapter{
			store: st, orders: &lifecycle.Orders{},
			log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			now: time.Now,
		}
		return automation.New(adapter, adapter, adapter.log)
	}

	// Term 1 fires: inst-a sleeps, inst-b is held back.
	term1 := newTerm()
	term1.Tick()

	if gotA := instanceSleepIntent(t, st, "inst-a"); gotA != 2 {
		t.Fatalf("after term 1: inst-a intent = %d, want 2", gotA)
	}
	if gotB := instanceSleepIntent(t, st, "inst-b"); gotB != 0 {
		t.Fatalf("after term 1: inst-b intent = %d, want 0 (held back)", gotB)
	}

	// Failover: Term 1 is gone; Term 2 starts with fresh memory.
	term2 := newTerm()
	term2.Tick()
	if gotB := instanceSleepIntent(t, st, "inst-b"); gotB != 0 {
		t.Fatalf("term 2 while inst-b still wakes: inst-b intent = %d, want 0", gotB)
	}

	// inst-b's wake lands -> Term 2 puts inst-b to sleep and records AUTO_SLEEP.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "inst-b", State: proto.InstRunning, SleepLevel: 0}); err != nil {
		t.Fatal(err)
	}
	term2.Tick()
	if gotB := instanceSleepIntent(t, st, "inst-b"); gotB != 2 {
		t.Fatalf("term 2 after inst-b woke: inst-b intent = %d, want 2", gotB)
	}

	events, err := st.DeploymentEventsByCode(dep.ID, []string{store.EventAutoSleep}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("AUTO_SLEEP event count = %d, want 2 (one for inst-a, one follow-up for inst-b)", len(events))
	}
	var seenInsts []string
	for _, ev := range events {
		var p struct {
			ScheduleID  uint     `json:"schedule_id"`
			ScheduledAt string   `json:"scheduled_at"`
			Instances   []string `json:"instances"`
		}
		if err := json.Unmarshal([]byte(ev.Data), &p); err != nil {
			t.Fatal(err)
		}
		if p.ScheduleID != sc.ID || p.ScheduledAt != occ.UTC().Format(time.RFC3339) {
			t.Fatalf("AUTO_SLEEP params = %+v, want schedule %d at %s", p, sc.ID, occ.UTC().Format(time.RFC3339))
		}
		seenInsts = append(seenInsts, p.Instances...)
	}
	slices.Sort(seenInsts)
	if !slices.Equal(seenInsts, []string{"inst-a", "inst-b"}) {
		t.Fatalf("AUTO_SLEEP covered instances = %v, want [inst-a inst-b]", seenInsts)
	}

	// Operator manually wakes inst-b, then another failover happens (Term 3):
	// both inst-a and inst-b are already in AUTO_SLEEP for occ, so Term 3 must
	// NOT put inst-b back to sleep.
	if err := st.OrderInstancesSleep(dep.ID, []string{"inst-b"}, 0, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	term3 := newTerm()
	term3.Tick()
	if gotB := instanceSleepIntent(t, st, "inst-b"); gotB != 0 {
		t.Fatalf("term 3 re-slept inst-b after operator wake: intent = %d, want 0", gotB)
	}

	// Whole-deployment completed sleep (no instances field in AUTO_SLEEP)
	// followed by a manual wake and failover must NOT re-sleep.
	depWhole, err := createDeployment(st, &store.Deployment{
		ModelID: 1, NodeID: node.ID, Name: "sched-whole", ServedName: "sched-whole",
		Engine: "vllm", Sleepable: true, State: store.DeployActive, Replicas: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	createInst(depWhole.ID, "inst-whole", 0, 0)
	scWhole := &store.LifecycleSchedule{
		DeploymentID: depWhole.ID, Action: store.ScheduleActionSleep,
		Weekdays: automation.AllWeekdays, Minute: occ.Hour()*60 + occ.Minute(), Timezone: "UTC",
		SleepLevel: 2, Enabled: true,
	}
	if err := st.CreateLifecycleSchedule(scWhole); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.LifecycleSchedule{}).Where("id = ?", scWhole.ID).Update("last_fired_at", prev).Error; err != nil {
		t.Fatal(err)
	}
	newTerm().Tick()
	if got := instanceSleepIntent(t, st, "inst-whole"); got != 2 {
		t.Fatalf("whole deployment scheduled sleep: intent = %d, want 2", got)
	}
	if err := st.OrderDeploymentSleep(depWhole.ID, 0, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	newTerm().Tick()
	if got := instanceSleepIntent(t, st, "inst-whole"); got != 0 {
		t.Fatalf("new term re-slept whole-deployment after manual wake: intent = %d, want 0", got)
	}
}

func instanceSleepIntent(t *testing.T, st *store.Store, uuid string) int {
	t.Helper()
	in, err := st.InstanceByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	return in.SleepIntent()
}

// PendingScheduledSleeps must skip missing deployments (store.ErrNotFound) but
// propagate transient GetDeployment store errors so Evaluator keeps
// sleepsRestored=false and retries on the next tick.
func TestPendingScheduledSleepsReturnsTransientGetDeploymentError(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "schedule-landing-transient-err"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	occ := time.Date(2026, 4, 6, 9, 0, 0, 0, time.UTC)
	adapter := &automationAdapter{store: st}
	missingSched := []automation.Schedule{{
		ID: 1, DeploymentID: 9999, Action: store.ScheduleActionSleep,
		Weekdays: automation.AllWeekdays, Minute: occ.Hour()*60 + occ.Minute(), Location: time.UTC,
		SleepLevel: 1, LastFiredAt: occ,
	}}
	// Genuine ErrNotFound is skipped without error.
	got, err := adapter.PendingScheduledSleeps(missingSched, occ.Add(time.Minute), automation.DefaultCatchUp)
	if err != nil || len(got) != 0 {
		t.Fatalf("missing deployment: got (%v, %v), want (nil, nil)", got, err)
	}

	// Transient store failure (closed DB) must return an error, not swallow it.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.PendingScheduledSleeps(missingSched, occ.Add(time.Minute), automation.DefaultCatchUp); err == nil {
		t.Fatal("closed store: PendingScheduledSleeps returned nil error, want transient error")
	}
}
