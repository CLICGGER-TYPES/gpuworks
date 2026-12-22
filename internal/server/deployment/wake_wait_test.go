package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

func yields(pref string) WakeWanted {
	return WakeWanted{WakeWait: WakeWait{Yield: true, YieldPref: pref}}
}

// waitedFor is the timeline entry of a wait for room.
func waitedFor(instances, yielded []string) restartEvent {
	return restartEvent{3, 7, store.EventKindAutomation, automation.EventWakeWaiting,
		map[string]any{"trigger": automation.TriggerOperator, "instances": instances, "yielded": yielded}}
}

// besideNeighbour is a and b asleep, a short of the memory n holds.
func besideNeighbour(tenant store.TenantID, policy string) *sleepFake {
	f := newSleepFake()
	f.asleep("a", "b")
	f.neighbour(tenant, policy)
	return f
}

func TestWaitingWakeLeavesTheRestWaiting(t *testing.T) {
	f := besideNeighbour(3, yieldpolicy.Idle)
	woken, err := wakeOrder(f, WakeWanted{WakeWait: WakeWait{Wait: true}})
	if err != nil {
		t.Fatal(err)
	}
	wantSame(t, woken.Waited, &WakeWaited{Woken: []string{"b"}, Waiting: []string{"a"}, Yielded: []string{}, YieldedHeld: []string{}})
	wantSame(t, f.wakes, []wakeWrite{{7, []string{"b"}, false, wokenBy("ann")}})
	wantSame(t, f.waits, [][]string{{"a"}})
	wantSame(t, f.events, []restartEvent{waitedFor([]string{"a"}, []string{})})
	f.wantCalls(t, "lock", "read 7", "instances 7", "match", "wake 7", "wait 7", "event WAKE_WAITING", "unlock")
	if f.sleeps != nil || f.unlocked != nil {
		t.Fatalf("sleeps %v, steps without the lock %q", f.sleeps, f.unlocked)
	}
}

// A wake that finds room for all waits for nothing, whether it would wait or
// yield.
func TestWaitingWakeThatFitsWaitsForNothing(t *testing.T) {
	for _, how := range []WakeWait{{Wait: true}, {Yield: true, YieldPref: yieldpolicy.LevelAuto}} {
		f := newSleepFake()
		f.asleep("a", "b")
		woken, err := wakeOrder(f, WakeWanted{WakeWait: how})
		if err != nil {
			t.Fatal(err)
		}
		wantSame(t, woken, Woken{Waited: &WakeWaited{Woken: []string{"a", "b"}, Waiting: []string{}, Yielded: []string{}, YieldedHeld: []string{}}})
		wantSame(t, f.wakes, []wakeWrite{{7, []string{"a", "b"}, true, wokenBy("ann")}})
		if f.waits != nil || f.events != nil || f.sleeps != nil {
			t.Fatalf("waits %v, events %v, sleeps %v", f.waits, f.events, f.sleeps)
		}
	}
}

// A yield puts the occupant to sleep before the rest is left waiting, with
// an entry on the occupant's timeline naming who it was for.
func TestYieldingWakePutsTheOccupantToSleep(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		tenant               store.TenantID
		policy, pref         string
		hostFree             int64
		level                int
		wakes                bool
		yielded, yieldedHeld []string
		others               int
	}{
		{"one a request wakes again", 3, yieldpolicy.Idle, yieldpolicy.LevelAuto, 60 << 30, 1, true, []string{"big"}, []string{}, 0},
		{"one that never yields by itself", 3, yieldpolicy.Never, yieldpolicy.LevelAuto, 60 << 30, 1, false, []string{"big"}, []string{"big"}, 0},
		{"a host short of memory", 3, yieldpolicy.Idle, yieldpolicy.LevelAuto, 10 << 30, 2, true, []string{"big"}, []string{}, 0},
		{"at L2", 3, yieldpolicy.Idle, yieldpolicy.LevelL2, 60 << 30, 2, true, []string{"big"}, []string{}, 0},
		{"another tenant's", 4, yieldpolicy.Never, yieldpolicy.LevelAuto, 60 << 30, 1, false, []string{}, []string{}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := besideNeighbour(tc.tenant, tc.policy)
			f.hostFree = tc.hostFree
			woken, err := wakeOrder(f, yields(tc.pref))
			if err != nil {
				t.Fatal(err)
			}
			wantSame(t, woken.Waited, &WakeWaited{Woken: []string{"b"}, Waiting: []string{"a"}, Yielded: tc.yielded, YieldedHeld: tc.yieldedHeld, YieldedOtherTenants: tc.others})
			wantSame(t, f.sleeps, []sleepWrite{{8, []string{"n"}, tc.level, proto.SleepModeWait, !tc.wakes, store.EventRecord{
				Kind: store.EventKindAutomation, Code: store.EventYieldedForWake,
				Params: map[string]any{"deployment": "chat", "for_deployment": uint(7), "instances": []string{"n"}, "level": tc.level, "wake_on_request": tc.wakes},
			}}})
			wantSame(t, f.waits, [][]string{{"a"}})
			wantSame(t, f.events, []restartEvent{waitedFor([]string{"a"}, tc.yielded)})
			f.wantCalls(t, "term lock", "read 7", "instances 7", "match", "wake 7", "sleep 8", "wait 7", "event WAKE_WAITING", "unlock")
			if f.unlocked != nil {
				t.Fatalf("steps without the lock %q", f.unlocked)
			}
		})
	}
}

// A refused yield puts nothing to sleep and leaves nothing waiting. What fit
// was woken before, and the refusal says so.
func TestYieldRefusals(t *testing.T) {
	cannotSleep := func(f *sleepFake) { f.deps[8].Sleepable = false }
	stillWaking := func(f *sleepFake) { f.waking("n") }
	blocked := func(text, params string) sleepRefused {
		return sleepRefused{kind: KindConflict, code: messages.ErrorWakeYieldBlocked, text: text, params: params}
	}
	inFlight := func(params string) sleepRefused {
		return sleepRefused{kind: KindConflict, code: messages.ErrorSleepWakeInFlight, text: wakeInFlightText, params: params, ignore: "waited_sec"}
	}
	for _, tc := range []struct {
		name    string
		tenant  store.TenantID
		edit    func(*sleepFake)
		refused sleepRefused
	}{
		{"an occupant that cannot sleep", 3, cannotSleep,
			blocked("cannot make room: big cannot be put to sleep", `{"occupants":["big"],"woken":["b"]}`)},
		{"another tenant's that cannot sleep", 4, cannotSleep,
			blocked("cannot make room:  cannot be put to sleep (and 1 deployments of other tenants)", `{"occupants":[],"other_tenants":1,"woken":["b"]}`)},
		{"a process outside the platform", 3, func(f *sleepFake) { f.node.GPUs[0].ForeignProcesses = `[{"pid":1}]` },
			blocked("cannot make room: process outside the platform cannot be put to sleep", `{"occupants":["process outside the platform"],"woken":["b"]}`)},
		{"an occupant still waking", 3, stillWaking, inFlight(`{"limit_sec":600,"occupants":["big"],"woken":["b"]}`)},
		{"another tenant's still waking", 4, stillWaking, inFlight(`{"limit_sec":600,"occupants":[],"other_tenants":1,"woken":["b"]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := besideNeighbour(tc.tenant, yieldpolicy.Idle)
			tc.edit(f)
			_, err := wakeOrder(f, yields(yieldpolicy.LevelAuto))
			tc.refused.check(t, err)
			wantSame(t, f.wakes, []wakeWrite{{7, []string{"b"}, false, wokenBy("ann")}})
			if f.sleeps != nil || f.waits != nil || f.events != nil {
				t.Fatalf("sleeps %v, waits %v, events %v", f.sleeps, f.waits, f.events)
			}
			f.wantCalls(t, "term lock", "read 7", "instances 7", "match", "wake 7", "unlock")
		})
	}
}

// The refusal of a yield to an occupant still waking says how long that wake
// has been in flight.
func TestYieldWhileWakingSaysHowLong(t *testing.T) {
	f := besideNeighbour(3, yieldpolicy.Idle)
	f.waking("n")
	_, err := wakeOrder(f, yields(yieldpolicy.LevelAuto))
	if !containsProductCode(err, messages.ErrorSleepWakeInFlight) {
		t.Fatalf("err = %v", err)
	}
	if waited, ok := productParams(t, err)["waited_sec"].(int); !ok || waited < 90 || waited > 600 {
		t.Fatalf("params = %v, want waited_sec from the wake's order", productParams(t, err))
	}
}

func TestWaitAndYieldFailures(t *testing.T) {
	disk := sleepRefused{kind: KindInternal, is: errSleepDisk}
	for _, tc := range []struct {
		name    string
		step    string
		waking  bool
		err     error
		slept   bool
		refused sleepRefused
	}{
		{"the occupant's deployment", "judge deployment 8", false, errSleepDisk, false, disk},
		{"the occupant's instances", "judge instances 8", false, errSleepDisk, false, disk},
		{"the occupant's wake", "judge wake order n", true, errSleepDisk, false, disk},
		{"the occupant's sleep", "sleep 8", false, errSleepDisk, false, disk},
		{"the occupant gone", "sleep 8", false, store.ErrNotFound, false, sleepRefused{kind: KindConflict, code: messages.ErrorReplicasChanged,
			text: "the replica changed since the request was read; read it again", params: `{}`}},
		{"the wait", "wait 7", false, errSleepDisk, true, disk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := besideNeighbour(3, yieldpolicy.Idle)
			if tc.waking {
				f.waking("n")
			}
			f.errs[tc.step] = tc.err
			_, err := wakeOrder(f, yields(yieldpolicy.LevelAuto))
			tc.refused.check(t, err)
			if !slices.Contains(f.calls, tc.step) {
				t.Fatalf("steps %q never reached %q", f.calls, tc.step)
			}
			if (f.sleeps != nil) != tc.slept || f.waits != nil || f.events != nil || f.held {
				t.Fatalf("sleeps %v, waits %v, events %v, lock kept %v", f.sleeps, f.waits, f.events, f.held)
			}
		})
	}
}
