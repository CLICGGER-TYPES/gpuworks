package proxy

import (
	"math/rand"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// The gateway judges sleep, wake on request and incomplete generations on its
// own rows, by the rules the controller and the API read from planning and
// store. Any row must get one answer from both.
func TestRoutingRulesAnswerAsPlanning(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	pick := func(values ...string) string { return values[r.Intn(len(values))] }
	seen := map[string]int{}
	for range 5000 {
		dep := &store.Deployment{Sleepable: r.Intn(3) > 0,
			YieldPolicy: pick("", yieldpolicy.Never, yieldpolicy.Idle, yieldpolicy.TimeSlice, yieldpolicy.Anytime),
			IdleSec:     r.Intn(100), SleepLevelPref: pick("", "l1", "l2"), MaxServeSec: r.Intn(100),
			Unfinished: pick("", "wait", "abort"), UnfinishedWaitSec: r.Intn(100), HoldMaxSec: r.Intn(100)}
		rows := make([]store.Instance, r.Intn(6))
		for i := range rows {
			rows[i] = store.Instance{UUID: string(rune('a' + i)), State: pick(proto.InstRunning, proto.InstRunning, proto.InstStarting, proto.InstFailed),
				Headless: r.Intn(2) == 0, NNodes: r.Intn(4), DistGroup: pick("", "g1", "g2"), DistAttempt: r.Intn(2),
				SleepLevel: r.Intn(2), SleepHeld: r.Intn(2) == 0,
				DesiredStateJSON: pick("", "{", `{"desired_sleep":0}`, `{"desired_sleep":2}`)}
		}
		gotDep, got := testPlaneDeployment(dep), testPlaneInstances(rows)
		if !reflect.DeepEqual(gotDep.Policy(), dep.Policy()) {
			t.Fatalf("policy %+v, store says %+v", gotDep.Policy(), dep.Policy())
		}
		incomplete := planning.GroupsIncomplete(rows)
		if g := groupsIncomplete(got); !reflect.DeepEqual(g, incomplete) {
			t.Fatalf("incomplete %v, planning says %v: %+v", g, incomplete, rows)
		}
		wakes := planning.RequestWakes(dep, rows)
		if g := requestWakes(gotDep, got); g != wakes {
			t.Fatalf("wakes %v, planning says %v: %+v", g, wakes, rows)
		}
		if len(incomplete) > 0 {
			seen["incomplete"]++
		}
		if wakes {
			seen["wakes"]++
		}
		for i := range rows {
			if g := got[i].Asleep(); g != planning.InstanceAsleep(&rows[i]) {
				t.Fatalf("asleep %v: %+v", g, rows[i])
			}
			for j := range rows {
				if g := sameGeneration(got[i], got[j]); g != planning.SameGeneration(rows[i], rows[j]) {
					t.Fatalf("same generation %v: %+v %+v", g, rows[i], rows[j])
				}
			}
		}
	}
	if seen["incomplete"] < 100 || seen["wakes"] < 100 {
		t.Fatalf("the rows do not exercise the rules: %v", seen)
	}
}

// The rows the gateway hands to the placement rules carry every field the
// rules' view declares.
func TestUnitViewsCarryEveryField(t *testing.T) {
	at := time.Unix(1, 0)
	row := store.Instance{ID: 1, UUID: "u", NodeID: 2, State: "failed", Headless: true, Role: "decode", NNodes: 3, NodeRank: 4,
		DistGroup: "g", DistAttempt: 5, GPUIndexes: "[0]", ScheduleExpl: "e", DesiredStateJSON: "d", Message: "m",
		RuntimeFailure: "f", FailedAt: &at, CreatedAt: at, UpdatedAt: at.Add(1)}
	view, own := reflect.ValueOf(toPlanningUnitViews(testPlaneInstances([]store.Instance{row}))[0]), reflect.ValueOf(row)
	for i := range view.NumField() {
		name := view.Type().Field(i).Name
		if view.Field(i).IsZero() || !reflect.DeepEqual(view.Field(i).Interface(), own.FieldByName(name).Interface()) {
			t.Errorf("%s = %v, the row has %v", name, view.Field(i), own.FieldByName(name))
		}
	}
}
