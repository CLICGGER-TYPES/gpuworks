package app

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The reason a scheduled sleep given up for a wake in flight records is the
// code of the refusal it kept meeting.
func TestTheWakeLandingReasonIsTheRefusalsCode(t *testing.T) {
	if automation.ReasonWakeLanding != messages.ErrorSleepWakeInFlight {
		t.Fatalf("automation.ReasonWakeLanding = %q, messages.ErrorSleepWakeInFlight = %q", automation.ReasonWakeLanding, messages.ErrorSleepWakeInFlight)
	}
}

// wakingSince makes auto-1 an instance ordered awake whose engine still
// reports L2, its wake ordered ago.
func wakingSince(t *testing.T, st *store.Store, dep *store.Deployment, ago time.Duration) {
	t.Helper()
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "auto-1", State: proto.InstRunning, SleepLevel: 2}); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.InstanceEvent{DeploymentID: dep.ID, Kind: store.EventKindLifecycle, Code: store.EventWakeOrdered,
		Data: `{"instances":["auto-1"]}`, CreatedAt: time.Now().UTC().Add(-ago)}).Error; err != nil {
		t.Fatal(err)
	}
}

// addAwakeReplica adds auto-2, awake, to the fixture's deployment.
func addAwakeReplica(t *testing.T, st *store.Store, dep *store.Deployment) {
	t.Helper()
	spec, _ := json.Marshal(proto.InstanceDesiredState{UUID: "auto-2", DesiredState: "running", Sleepable: true})
	if _, err := st.CreateInstance(&store.Instance{UUID: "auto-2", DeploymentID: dep.ID, NodeID: dep.NodeID, State: proto.InstRunning, GPUIndexes: "[0]", NNodes: 1, DesiredStateJSON: string(spec)}); err != nil {
		t.Fatal(err)
	}
}

// While an instance's wake has not landed, within planning.WakeLandingLimit,
// a sleep holds it back: a schedule's sleep puts the deployment's other
// replicas to sleep and returns it as held back, and refuses with
// automation.ErrWakeLanding (keeping the code) when it is the only one; a
// yield, which makes room only when all it names sleep, is refused whole.
// Once the wake lands it sleeps.
func TestTheAdaptersHoldBackAWakeInFlight(t *testing.T) {
	adapter, st, dep := automationFixture(t)
	residency := &residencyAdapter{store: st, orders: adapter.orders, now: time.Now}
	wakingSince(t, st, dep, time.Minute)

	for name, sleep := range map[string]func() error{
		"schedule": func() error { _, err := adapter.Sleep(dep.ID, 2, true, nil, nil); return err },
		"yield":    func() error { _, err := residency.Yield(dep.ID, []string{"auto-1"}, false, nil); return err },
	} {
		err := sleep()
		if !errors.Is(err, automation.ErrWakeLanding) {
			t.Fatalf("%s: err = %v, want automation.ErrWakeLanding", name, err)
		}
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorSleepWakeInFlight {
			t.Fatalf("%s: err = %v, want the SLEEP_WAKE_IN_FLIGHT code kept", name, err)
		}
		if got := intentOf(t, st, "auto-1"); got != 0 {
			t.Fatalf("%s: a refused sleep wrote intent %d", name, got)
		}
	}

	addAwakeReplica(t, st, dep)
	if _, err := residency.Yield(dep.ID, []string{"auto-1", "auto-2"}, false, nil); !errors.Is(err, automation.ErrWakeLanding) || intentOf(t, st, "auto-2") != 0 {
		t.Fatalf("a yield of both: err %v, auto-2 intent %d; want refused whole", err, intentOf(t, st, "auto-2"))
	}
	result, err := adapter.Sleep(dep.ID, 2, true, nil, nil)
	if err != nil || !slices.Equal(result.Slept, []string{"auto-2"}) || !slices.Equal(result.HeldBack, []string{"auto-1"}) {
		t.Fatalf("a schedule's sleep with auto-1 waking: %+v %v, want auto-2 asleep and auto-1 held back", result, err)
	}
	if intentOf(t, st, "auto-2") != 2 || intentOf(t, st, "auto-1") != 0 {
		t.Fatalf("intents auto-1 %d auto-2 %d, want 0 and 2", intentOf(t, st, "auto-1"), intentOf(t, st, "auto-2"))
	}

	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "auto-1", State: proto.InstRunning, SleepLevel: 0}); err != nil {
		t.Fatal(err)
	}
	result, err = adapter.Sleep(dep.ID, 2, true, []string{"auto-1", "gone"}, nil)
	if err != nil || !slices.Equal(result.Slept, []string{"auto-1"}) || len(result.HeldBack) != 0 || intentOf(t, st, "auto-1") != 2 {
		t.Fatalf("after the wake landed: %+v %v intent %d", result, err, intentOf(t, st, "auto-1"))
	}
	if events, _ := st.DeploymentEventsByCode(dep.ID, []string{planning.EventWakeNotLanded}, 10); len(events) != 0 {
		t.Fatalf("WAKE_NOT_LANDED recorded for wakes within the limit: %v", events)
	}
}

// A wake that has not landed within planning.WakeLandingLimit has failed: it
// holds nothing back, the sleep goes ahead, and WAKE_NOT_LANDED is recorded
// once on the deployment's timeline with the instances, how long the wake
// waited and the limit.
func TestAWakeNotLandedWithinTheLimitHoldsNothingBack(t *testing.T) {
	adapter, st, dep := automationFixture(t)
	wakingSince(t, st, dep, planning.WakeLandingLimit+time.Minute)
	seenWakingFor(adapter.orders, dep.ID, "auto-1", planning.WakeLandingLimit+time.Minute)
	result, err := adapter.Sleep(dep.ID, 2, true, nil, nil)
	if err != nil || len(result.HeldBack) != 0 || intentOf(t, st, "auto-1") != 2 {
		t.Fatalf("sleep past the limit: %+v %v intent %d, want it asleep", result, err, intentOf(t, st, "auto-1"))
	}
	if _, err := adapter.Sleep(dep.ID, 2, true, nil, nil); err != nil {
		t.Fatal(err)
	}
	events, err := st.DeploymentEventsByCode(dep.ID, []string{planning.EventWakeNotLanded}, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("WAKE_NOT_LANDED events = %v %v, want one", events, err)
	}
	var params struct {
		Instances []string `json:"instances"`
		WaitedSec int      `json:"waited_sec"`
		LimitSec  int      `json:"limit_sec"`
	}
	if err := json.Unmarshal([]byte(events[0].Data), &params); err != nil {
		t.Fatal(err)
	}
	limit := int(planning.WakeLandingLimit / time.Second)
	if !slices.Equal(params.Instances, []string{"auto-1"}) || params.LimitSec != limit || params.WaitedSec < limit+60 || params.WaitedSec > limit+120 {
		t.Fatalf("WAKE_NOT_LANDED params = %+v (%s)", params, events[0].Data)
	}
	if events[0].Kind != store.EventKindAutomation {
		t.Fatalf("kind = %q, want automation", events[0].Kind)
	}
}
