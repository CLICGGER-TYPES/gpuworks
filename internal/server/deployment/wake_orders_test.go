package deployment

import (
	"context"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// What a wake of a alone, on the card it shares with a 20 GiB neighbour
// called big, is refused with.
const (
	shortText    = "GPU [0] on node gpu-a cannot take the sleeping instance back: 16.0 GiB short; stop or sleep big first"
	shortRefusal = `{"instances":["a"],"node":"gpu-a","gpu_indexes":[0],"shortfall_gib":"16.0","occupants":["big"]}`
	shortParams  = `{"can_yield":true,"gpu_indexes":[0],"held_by":"occupants","node":"gpu-a","occupants":["big"],"refused":[` + shortRefusal +
		`],"shortfall_gib":"16.0","shortfalls":[{"free_bytes":4294967296,"gpu_index":0,"held_outside":false,"need_bytes":21474836480,"occupants":["big"],"sleepers":null}],"sleepers":[]}`
)

// wakeOrder is one operator's wake, given as the handlers give it.
func wakeOrder(f *sleepFake, want WakeWanted) (Woken, error) {
	turn, err := f.orders().LockForWake(context.Background(), want.WakeWait)
	if err != nil {
		return Woken{}, err
	}
	defer turn.Unlock()
	target, err := turn.Of(7)
	if err != nil {
		return Woken{}, err
	}
	return target.Wake(want, "ann")
}

// wakeReplicaOrder is wakeOrder for the replica a fills.
func wakeReplicaOrder(f *sleepFake, want WakeWanted) (Woken, error) {
	turn, err := f.orders().LockForWake(context.Background(), want.WakeWait)
	if err != nil {
		return Woken{}, err
	}
	defer turn.Unlock()
	return turn.WakeReplica(f.deps[7], []store.Instance{*f.instance("a")}, want.WakeWait, "ann")
}

func wokenBy(actor string) store.WakeRecord {
	return store.WakeRecord{Code: store.EventWakeOrdered, Params: map[string]any{"actor": actor}}
}

func TestWakeIsWrittenWithItsEntry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*sleepFake)
		order func(*sleepFake, WakeWanted) (Woken, error)
		want  WakeWanted
		wrote wakeWrite
		calls []string
	}{
		{"the whole deployment", func(f *sleepFake) { f.asleep("a", "b") }, wakeOrder, WakeWanted{},
			wakeWrite{7, []string{"a", "b"}, true, wokenBy("ann")},
			[]string{"lock", "read 7", "instances 7", "match", "wake 7", "unlock"}},
		{"a role", func(f *sleepFake) { f.pd(); f.asleep("a", "b") }, wakeOrder, WakeWanted{Role: "prefill"},
			wakeWrite{7, []string{"a"}, false, wokenBy("ann")},
			[]string{"lock", "read 7", "instances 7", "instances 7", "match", "wake 7", "unlock"}},
		{"a role the mode needs", func(f *sleepFake) { f.pd(); f.asleep("a", "b") }, wakeOrder, WakeWanted{Role: "decode"},
			wakeWrite{7, []string{"b"}, false, wokenBy("ann")},
			[]string{"lock", "read 7", "instances 7", "instances 7", "match", "wake 7", "unlock"}},
		{"a replica", func(f *sleepFake) { f.asleep("a", "b") }, wakeReplicaOrder, WakeWanted{},
			wakeWrite{7, []string{"a"}, false, wokenBy("ann")},
			[]string{"lock", "instances 7", "match", "wake 7", "unlock"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFake()
			tc.edit(f)
			woken, err := tc.order(f, tc.want)
			if err != nil {
				t.Fatal(err)
			}
			wantSame(t, woken, Woken{Instances: tc.wrote.uuids})
			wantSame(t, f.wakes, []wakeWrite{tc.wrote})
			f.wantCalls(t, tc.calls...)
			if f.sleeps != nil || f.waits != nil || f.events != nil || f.unlocked != nil {
				t.Fatalf("sleeps %v, waits %v, events %v, steps without the lock %q", f.sleeps, f.waits, f.events, f.unlocked)
			}
		})
	}
}

// Waking a deployment none of whose instances holds a sleep withdraws the
// deployment-wide order, with no entry: nothing was ordered awake.
func TestWakeOfNoSleeperLeavesNoEntry(t *testing.T) {
	f := newSleepFake()
	for i := range f.insts {
		f.insts[i].DesiredStateJSON = ""
	}
	woken, err := wakeOrder(f, WakeWanted{})
	if err != nil {
		t.Fatal(err)
	}
	wantSame(t, woken, Woken{Instances: []string{}})
	wantSame(t, f.wakes, []wakeWrite{{dep: 7, uuids: []string{}, whole: true}})
}

// A partial wake wakes what fits, names it alone and lists the rest.
func TestPartialWakeListsWhatDoesNotFit(t *testing.T) {
	f := newSleepFake()
	f.asleep("a", "b")
	f.neighbour(3, yieldpolicy.Never)
	woken, err := wakeOrder(f, WakeWanted{Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	wantSame(t, woken.Instances, []string{"b"})
	wantWire(t, woken.Refused, `[`+shortRefusal+`]`)
	wantSame(t, f.wakes, []wakeWrite{{7, []string{"b"}, false, wokenBy("ann")}})
}

func TestWakeRefusals(t *testing.T) {
	short := func(f *sleepFake) {
		// a alone: an awake b would be named by the wake, and fit.
		f.insts, f.deps[7].Replicas = f.insts[:1], 1
		f.asleep("a")
		f.neighbour(3, yieldpolicy.Never)
	}
	refusedShort := sleepRefused{kind: KindConflict, code: messages.ErrorWakeInsufficientGPUMemory, text: shortText, params: shortParams}
	disabled := sleepRefused{kind: KindConflict, code: messages.ErrorTenantDisabled, text: messages.TenantDisabled().Error(), params: `{}`}
	tenantDisabled := func(f *sleepFake) {
		f.asleep("a", "b")
		f.errs["wake 7"] = store.ErrTenantDisabled
	}
	for _, tc := range []struct {
		name    string
		edit    func(*sleepFake)
		order   func(*sleepFake, WakeWanted) (Woken, error)
		want    WakeWanted
		refused sleepRefused
	}{
		{"no room", short, wakeOrder, WakeWanted{}, refusedShort},
		{"no room for any part", short, wakeOrder, WakeWanted{Partial: true}, refusedShort},
		{"no room for a replica", short, wakeReplicaOrder, WakeWanted{}, refusedShort},
		{"sleep not enabled", func(f *sleepFake) { f.deps[7].Sleepable = false }, wakeOrder, WakeWanted{},
			sleepRefused{kind: KindInvalid, code: messages.ErrorSleepNotEnabled, text: "sleep mode was not enabled for this deployment", params: `{"engine":"vllm"}`}},
		{"a role of a deployment that is not PD", func(*sleepFake) {}, wakeOrder, WakeWanted{Role: "prefill"},
			sleepRefused{kind: KindInvalid, code: messages.ErrorPDNotPD, text: "deployment is not PD disaggregated", params: `{}`}},
		{"an unknown role", (*sleepFake).pd, wakeOrder, WakeWanted{Role: "encode"},
			sleepRefused{kind: KindInvalid, code: messages.ErrorPDRoleUnknown, text: "the role is not a role of this deployment", params: `{"mode":"vllm-nixl-ucx","role":"encode"}`}},
		{"a disabled tenant", tenantDisabled, wakeOrder, WakeWanted{}, disabled},
		{"a disabled tenant's replica", tenantDisabled, wakeReplicaOrder, WakeWanted{}, disabled},
		{"a disabled tenant's waiting wake", tenantDisabled, wakeOrder, WakeWanted{WakeWait: WakeWait{Wait: true}}, disabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFake()
			tc.edit(f)
			_, err := tc.order(f, tc.want)
			tc.refused.check(t, err)
			f.wantUntouched(t)
			if f.held {
				t.Fatal("the lock was kept")
			}
		})
	}
}

func TestWakeReadAndWriteFailures(t *testing.T) {
	disk := sleepRefused{kind: KindInternal, is: errSleepDisk}
	gone := sleepRefused{kind: KindInternal, is: store.ErrNotFound}
	waits := WakeWanted{WakeWait: WakeWait{Wait: true}}
	for _, tc := range []struct {
		name    string
		step    string
		order   func(*sleepFake, WakeWanted) (Woken, error)
		want    WakeWanted
		err     error
		refused sleepRefused
	}{
		{"deployment", "read 7", wakeOrder, WakeWanted{}, errSleepDisk, sleepRefused{kind: KindNotFound, is: errSleepDisk}},
		{"instances", "instances 7", wakeOrder, WakeWanted{}, errSleepDisk, disk},
		{"instances of a replica's", "instances 7", wakeReplicaOrder, WakeWanted{}, errSleepDisk, disk},
		// The instances are read before the role is judged.
		{"instances before the role", "instances 7", wakeOrder, WakeWanted{Role: "encode"}, errSleepDisk, disk},
		{"match", "match", wakeOrder, WakeWanted{}, errSleepDisk, disk},
		{"match of a replica's", "match", wakeReplicaOrder, WakeWanted{}, errSleepDisk, disk},
		{"node", "judge node 1", wakeOrder, WakeWanted{}, errSleepDisk, disk},
		{"write", "wake 7", wakeOrder, WakeWanted{}, errSleepDisk, disk},
		{"write of a replica's", "wake 7", wakeReplicaOrder, WakeWanted{}, errSleepDisk, disk},
		{"write of a waiting wake", "wake 7", wakeOrder, waits, errSleepDisk, disk},
		{"instance gone", "wake 7", wakeOrder, WakeWanted{}, store.ErrNotFound, gone},
		{"replica's member gone from a waiting wake", "wake 7", wakeReplicaOrder, waits, store.ErrNotFound, gone},
		{"replica's member gone", "wake 7", wakeReplicaOrder, WakeWanted{}, store.ErrNotFound, sleepRefused{kind: KindConflict, code: messages.ErrorReplicasChanged,
			text: "the replica changed since the request was read; read it again", params: `{}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFake()
			f.asleep("a", "b")
			f.errs[tc.step] = tc.err
			_, err := tc.order(f, tc.want)
			tc.refused.check(t, err)
			f.wantUntouched(t)
			if f.held {
				t.Fatal("the lock was kept")
			}
		})
	}
}

// endWaiting is the end of deployment 7's waiting wakes, given as the
// handler gives it: the deployment found before the lock is taken.
func endWaiting(f *sleepFake) ([]string, error) {
	orders := f.orders()
	dep, err := orders.Find(7)
	if err != nil {
		return nil, err
	}
	turn := orders.Lock()
	defer turn.Unlock()
	return turn.EndWakeWaiting(dep)
}

func TestEndWakeWaiting(t *testing.T) {
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		waiting []string
		want    []string
		ended   [][]string
	}{
		{"both wait, listed in order", []string{"b", "a"}, []string{"a", "b"}, [][]string{{"b", "a"}}},
		{"one waits", []string{"b"}, []string{"b"}, [][]string{{"b"}}},
		{"none waits", nil, []string{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFake()
			f.insts[0], f.insts[1] = f.insts[1], f.insts[0]
			for _, uuid := range tc.waiting {
				f.instance(uuid).WakeWaitingSince = &since
			}
			ended, err := endWaiting(f)
			if err != nil {
				t.Fatal(err)
			}
			wantSame(t, ended, tc.want)
			wantSame(t, f.ended, tc.ended)
			f.wantCalls(t, "read 7", "lock", "instances 7", "end wait 7", "unlock")
			wantSame(t, f.unlocked, []string{"read 7"})
			if f.events != nil {
				t.Fatalf("events = %v", f.events)
			}
		})
	}
}

func TestEndWakeWaitingFailures(t *testing.T) {
	for step, tc := range map[string]struct {
		kind  Kind
		calls []string
	}{
		"read 7":      {KindNotFound, []string{"read 7"}},
		"instances 7": {KindInternal, []string{"read 7", "lock", "instances 7", "unlock"}},
		"end wait 7":  {KindInternal, []string{"read 7", "lock", "instances 7", "end wait 7", "unlock"}},
	} {
		t.Run(step, func(t *testing.T) {
			f := newSleepFake()
			f.instance("a").WakeWaitingSince = new(time.Time)
			f.errs[step] = errSleepDisk
			_, err := endWaiting(f)
			sleepRefused{kind: tc.kind, is: errSleepDisk}.check(t, err)
			f.wantUntouched(t)
			f.wantCalls(t, tc.calls...)
		})
	}
}
