package deployment

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

const wakeInFlightText = "the instances are still waking: their wake has not landed yet; try again once they are awake"

var sleepAtL1 = SleepWanted{Level: proto.SleepLevelL1, Mode: proto.SleepModeWait}

// sleepOrder is one operator's sleep, given as the handlers give it: the
// term lock, the deployment, the order, and the lock let go.
func sleepOrder(f *sleepFake, want SleepWanted) (Slept, error) {
	turn, err := f.orders().LockForTerm(context.Background())
	if err != nil {
		return Slept{}, err
	}
	defer turn.Unlock()
	target, err := turn.Of(7)
	if err != nil {
		return Slept{}, err
	}
	return target.Sleep(want, "ann")
}

// sleepReplicaOrder is sleepOrder for the replica a fills.
func sleepReplicaOrder(f *sleepFake, want SleepWanted) (Slept, error) {
	turn, err := f.orders().LockForTerm(context.Background())
	if err != nil {
		return Slept{}, err
	}
	defer turn.Unlock()
	return turn.SleepReplica(f.deps[7], []store.Instance{*f.instance("a")}, want, "ann")
}

func TestSleepIsWrittenWithItsEntry(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name   string
		edit   func(*sleepFake)
		order  func(*sleepFake, SleepWanted) (Slept, error)
		want   SleepWanted
		uuids  []string // the order names; nil for the whole deployment
		named  []string
		held   bool
		params string
	}{
		{name: "the whole deployment", order: sleepOrder, want: sleepAtL1, held: true,
			params: `{"actor":"ann","level":1,"mode":"wait","scope":"deployment","wake_on_request":false}`},
		{name: "a deployment that yields is woken by a request", edit: func(f *sleepFake) { f.deps[7].YieldPolicy = yieldpolicy.Idle },
			order: sleepOrder, want: sleepAtL1, uuids: []string{"a", "b"},
			params: `{"actor":"ann","level":1,"mode":"wait","scope":"deployment","wake_on_request":true}`},
		{name: "held although the deployment yields", edit: func(f *sleepFake) { f.deps[7].YieldPolicy = yieldpolicy.Idle },
			order: sleepOrder, want: SleepWanted{Level: 2, Mode: proto.SleepModeAbort, WakeOnRequest: &no}, held: true,
			params: `{"actor":"ann","level":2,"mode":"abort","scope":"deployment","wake_on_request":false}`},
		{name: "woken by a request although the deployment does not yield", order: sleepOrder,
			want: SleepWanted{Level: 2, Mode: proto.SleepModeWait, WakeOnRequest: &yes}, uuids: []string{"a", "b"},
			params: `{"actor":"ann","level":2,"mode":"wait","scope":"deployment","wake_on_request":true}`},
		{name: "a role", edit: (*sleepFake).pd, order: sleepOrder,
			want: SleepWanted{Level: 1, Mode: proto.SleepModeWait, Role: "prefill"}, uuids: []string{"a"}, named: []string{"a"}, held: true,
			params: `{"actor":"ann","instances":["a"],"level":1,"mode":"wait","role":"prefill","scope":"role","wake_on_request":false}`},
		{name: "a replica", order: sleepReplicaOrder, want: sleepAtL1, uuids: []string{"a"}, named: []string{"a"}, held: true,
			params: `{"actor":"ann","instances":["a"],"level":1,"mode":"wait","scope":"replica","wake_on_request":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			slept, err := tc.order(f, tc.want)
			if err != nil {
				t.Fatal(err)
			}
			if slept.Level != tc.want.Level || slept.WakeOnRequest == tc.held || slept.HeldBack != nil || slept.Instances != nil {
				t.Fatalf("slept = %+v", slept)
			}
			wantSame(t, slept.Named, tc.named)
			if len(f.sleeps) != 1 {
				t.Fatalf("sleeps = %+v, want one", f.sleeps)
			}
			got := f.sleeps[0]
			wantWire(t, got.rec.Params, tc.params)
			got.rec.Params = nil
			wantSame(t, got, sleepWrite{dep: 7, uuids: tc.uuids, level: tc.want.Level, mode: tc.want.Mode, held: tc.held,
				rec: store.EventRecord{Kind: store.EventKindLifecycle, Code: store.EventSleepOrdered}})
			if f.events != nil || f.unlocked != nil {
				t.Fatalf("events %v, steps without the lock %q", f.events, f.unlocked)
			}
			if len(tc.named) == 1 && tc.want.Role == "" {
				f.wantCalls(t, "term lock", "sleep 7", "unlock")
			} else {
				f.wantCalls(t, "term lock", "read 7", "instances 7", "sleep 7", "unlock")
			}
		})
	}
}

// A request that names no user leaves the entry without an actor.
func TestSleepByNobodyNamesNoActor(t *testing.T) {
	f := newSleepFake()
	turn := f.orders().Lock()
	defer turn.Unlock()
	target, err := turn.Of(7)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.Sleep(sleepAtL1, ""); err != nil {
		t.Fatal(err)
	}
	wantWire(t, f.sleeps[0].rec.Params, `{"level":1,"mode":"wait","scope":"deployment","wake_on_request":false}`)
}

// An instance whose wake has not landed is held back, and the order and its
// entry name the ones put to sleep.
func TestSleepHoldsBackAWakeInFlight(t *testing.T) {
	f := newSleepFake()
	f.waking("a")
	slept, err := sleepOrder(f, sleepAtL1)
	if err != nil {
		t.Fatal(err)
	}
	if len(slept.HeldBack) != 1 || slept.HeldBack[0].Instance != "a" || slept.HeldBack[0].Refusal.Code != messages.ErrorSleepWakeInFlight {
		t.Fatalf("held back = %+v", slept.HeldBack)
	}
	wantSame(t, slept.Instances, []string{"b"})
	wantSame(t, f.sleeps[0].uuids, []string{"b"})
	wantWire(t, f.sleeps[0].rec.Params, `{"actor":"ann","instances":["b"],"level":1,"mode":"wait","scope":"deployment","wake_on_request":false}`)
}

// By role, the answer still says what the order was for while the entry
// names only what slept.
func TestSleepByRoleHoldsBackAWakeInFlight(t *testing.T) {
	f := newSleepFake()
	f.pd()
	f.instance("b").Role = "prefill"
	f.waking("a")
	slept, err := sleepOrder(f, SleepWanted{Level: 1, Mode: proto.SleepModeWait, Role: "prefill"})
	if err != nil {
		t.Fatal(err)
	}
	wantSame(t, slept.Named, []string{"a", "b"})
	wantSame(t, slept.Instances, []string{"b"})
	wantWire(t, f.sleeps[0].rec.Params, `{"actor":"ann","instances":["b"],"level":1,"mode":"wait","role":"prefill","scope":"role","wake_on_request":false}`)
}

func TestSleepRefusals(t *testing.T) {
	role := func(name string) SleepWanted { return SleepWanted{Level: 1, Mode: proto.SleepModeWait, Role: name} }
	noSleepCard := func(f *sleepFake) {
		f.node.GPUVendor = accelerator.VendorKunlunxin
		for i := range f.node.GPUs {
			f.node.GPUs[i].Vendor = accelerator.VendorKunlunxin
		}
	}
	cardRefused := sleepRefused{kind: KindInvalid, code: messages.ErrorAcceleratorFeatureUnsupported, text: "the selected accelerator does not support sleep mode",
		params: `{"engine":"vllm","feature":"engine_sleep","vendor":"` + accelerator.VendorBrand(accelerator.VendorKunlunxin) + `"}`}
	hostRefused := func(need string) sleepRefused {
		return sleepRefused{kind: KindConflict, code: messages.ErrorSleepHostMemoryInsufficient,
			text:   "the node's host memory cannot hold the weights an L1 sleep moves there; sleep at L2 instead",
			params: `{"available_gib":"10.0","need_gib":"` + need + `","node":"gpu-a"}`}
	}
	for _, tc := range []struct {
		name    string
		edit    func(*sleepFake)
		order   func(*sleepFake, SleepWanted) (Slept, error)
		want    SleepWanted
		refused sleepRefused
	}{
		{"sleep not enabled", func(f *sleepFake) { f.deps[7].Sleepable = false }, sleepOrder, sleepAtL1,
			sleepRefused{kind: KindInvalid, code: messages.ErrorSleepNotEnabled, text: "sleep mode was not enabled for this deployment", params: `{"engine":"vllm"}`}},
		{"an engine that cannot sleep", func(f *sleepFake) { f.deps[7].Engine = "acme" }, sleepOrder, sleepAtL1,
			sleepRefused{kind: KindInvalid, code: messages.ErrorSleepEngineUnsupported, text: "the deployment's engine does not support sleep mode", params: `{"engine":"acme"}`}},
		{"a role of a deployment that is not PD", func(*sleepFake) {}, sleepOrder, role("prefill"),
			sleepRefused{kind: KindInvalid, code: messages.ErrorPDNotPD, text: "deployment is not PD disaggregated", params: `{}`}},
		{"an unknown role", (*sleepFake).pd, sleepOrder, role("encode"),
			sleepRefused{kind: KindInvalid, code: messages.ErrorPDRoleUnknown, text: "the role is not a role of this deployment", params: `{"mode":"vllm-nixl-ucx","role":"encode"}`}},
		{"a role the mode needs", (*sleepFake).pd, sleepOrder, role("decode"),
			sleepRefused{kind: KindInvalid, code: messages.ErrorSleepRoleCannotEmpty, text: "the role cannot be left without an awake instance; sleep the whole deployment instead", params: `{"role":"decode"}`}},
		{"a card that cannot sleep", noSleepCard, sleepOrder, sleepAtL1, cardRefused},
		{"a card that cannot sleep, by role", func(f *sleepFake) { f.pd(); noSleepCard(f) }, sleepOrder, role("prefill"), cardRefused},
		{"a card that cannot sleep, by replica", noSleepCard, sleepReplicaOrder, sleepAtL1, cardRefused},
		{"host memory", func(f *sleepFake) { f.hostFree = 10 << 30 }, sleepOrder, sleepAtL1, hostRefused("32.0")},
		{"host memory, by replica", func(f *sleepFake) { f.hostFree = 10 << 30 }, sleepReplicaOrder, sleepAtL1, hostRefused("16.0")},
		{"every wake in flight", func(f *sleepFake) { f.waking("a", "b") }, sleepOrder, sleepAtL1,
			sleepRefused{kind: KindConflict, code: messages.ErrorSleepWakeInFlight, text: wakeInFlightText, params: `{"instances":["a","b"],"limit_sec":600}`, ignore: "waited_sec"}},
		{"a replica's wake in flight", func(f *sleepFake) { f.waking("a") }, sleepReplicaOrder, sleepAtL1,
			sleepRefused{kind: KindConflict, code: messages.ErrorSleepWakeInFlight, text: wakeInFlightText, params: `{"instances":["a"],"limit_sec":600}`, ignore: "waited_sec"}},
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

func TestSleepReadAndWriteFailures(t *testing.T) {
	disk := sleepRefused{kind: KindInternal, is: errSleepDisk}
	for _, tc := range []struct {
		step    string
		edit    func(*sleepFake)
		order   func(*sleepFake, SleepWanted) (Slept, error)
		role    string
		err     error
		refused sleepRefused
	}{
		{"read 7", nil, sleepOrder, "", errSleepDisk, sleepRefused{kind: KindNotFound, is: errSleepDisk}},
		{"instances 7", nil, sleepOrder, "", errSleepDisk, disk},
		{"instances 7", (*sleepFake).pd, sleepOrder, "prefill", errSleepDisk, disk},
		{"judge node 1", nil, sleepOrder, "", errSleepDisk, disk},
		{"judge node 1", (*sleepFake).pd, sleepOrder, "prefill", errSleepDisk, disk},
		{"judge node 1", nil, sleepReplicaOrder, "", errSleepDisk, disk},
		{"judge instances 7", nil, sleepOrder, "", errSleepDisk, disk},
		{"judge instances 7", nil, sleepReplicaOrder, "", errSleepDisk, disk},
		{"judge wake order a", func(f *sleepFake) { f.waking("a") }, sleepOrder, "", errSleepDisk, disk},
		{"sleep 7", nil, sleepOrder, "", errSleepDisk, disk},
		{"sleep 7", (*sleepFake).pd, sleepOrder, "prefill", errSleepDisk, disk},
		{"sleep 7", nil, sleepReplicaOrder, "", errSleepDisk, disk},
		// An instance gone since it was read is the replicas changing only
		// for the order that names one replica.
		{"sleep 7", (*sleepFake).pd, sleepOrder, "prefill", store.ErrNotFound, sleepRefused{kind: KindInternal, is: store.ErrNotFound}},
		{"sleep 7", nil, sleepReplicaOrder, "", store.ErrNotFound, sleepRefused{kind: KindConflict, code: messages.ErrorReplicasChanged,
			text: "the replica changed since the request was read; read it again", params: `{}`}},
	} {
		t.Run(tc.step+" "+tc.role, func(t *testing.T) {
			f := newSleepFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			f.errs[tc.step] = tc.err
			_, err := tc.order(f, SleepWanted{Level: 1, Mode: proto.SleepModeWait, Role: tc.role})
			tc.refused.check(t, err)
			f.wantUntouched(t)
			if f.held {
				t.Fatal("the lock was kept")
			}
		})
	}
}

// A deployment that is missing or another tenant's does not exist, for a
// sleep or wake and for the end of a wait.
func TestAnOrderForAMissingDeployment(t *testing.T) {
	for name, id := range map[string]uint{"missing": 9, "another tenant's": 8} {
		t.Run(name, func(t *testing.T) {
			f := newSleepFake()
			f.neighbour(4, yieldpolicy.Never)
			orders := f.orders()
			_, err := orders.Find(id)
			sleepRefused{kind: KindNotFound, is: store.ErrNotFound}.check(t, err)
			turn := orders.Lock()
			defer turn.Unlock()
			_, err = turn.Of(id)
			sleepRefused{kind: KindNotFound, is: store.ErrNotFound}.check(t, err)
		})
	}
}

// Only an order that puts deployments to sleep waits for the term; one that
// waits too long is refused for now, having read and written nothing.
func TestOnlyAnOrderThatSleepsWaitsForTheTerm(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lock  func(context.Context, *SleepOrders) (*OrderTurn, error)
		waits bool
	}{
		{"sleep", func(ctx context.Context, o *SleepOrders) (*OrderTurn, error) { return o.LockForTerm(ctx) }, true},
		{"yielding wake", func(ctx context.Context, o *SleepOrders) (*OrderTurn, error) {
			return o.LockForWake(ctx, WakeWait{Yield: true})
		}, true},
		{"waiting wake", func(ctx context.Context, o *SleepOrders) (*OrderTurn, error) {
			return o.LockForWake(ctx, WakeWait{Wait: true})
		}, false},
		{"wake", func(ctx context.Context, o *SleepOrders) (*OrderTurn, error) { return o.LockForWake(ctx, WakeWait{}) }, false},
		{"release", func(_ context.Context, o *SleepOrders) (*OrderTurn, error) { return o.Lock(), nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFake()
			f.termPending = true
			turn, err := tc.lock(t.Context(), f.orders())
			if !tc.waits {
				if err != nil {
					t.Fatal(err)
				}
				turn.Unlock()
				f.wantCalls(t, "lock", "unlock")
				return
			}
			var refusal *messages.Refusal
			if turn != nil || !errors.As(err, &refusal) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("turn %v, err = %v, want a refusal once the wait is over", turn, err)
			}
			if refusal.Code() != messages.ErrorSleepTermNotReady || refusal.RetryAfter != time.Second || refusal.Reason != "controller_term_starting" ||
				refusal.Error() != "leader failover is still finishing; try again in a moment" || len(refusal.Params()) != 0 {
				t.Fatalf("refusal = %+v", refusal)
			}
			f.wantCalls(t, "term lock")
			f.wantUntouched(t)
		})
	}
}

// release is one release of deployment 7's holds.
func release(f *sleepFake) ([]string, error) {
	turn := f.orders().Lock()
	defer turn.Unlock()
	target, err := turn.Of(7)
	if err != nil {
		return nil, err
	}
	return target.ReleaseHold("ann")
}

func TestReleaseHoldRecordsWhatItReleased(t *testing.T) {
	f := newSleepFake()
	f.holds = []string{"b", "a"}
	released, err := release(f)
	if err != nil {
		t.Fatal(err)
	}
	wantSame(t, released, []string{"b", "a"})
	wantSame(t, f.events, []restartEvent{{3, 7, store.EventKindLifecycle, store.EventSleepHoldReleased, map[string]any{"instances": []string{"b", "a"}, "actor": "ann"}}})
	f.wantCalls(t, "lock", "read 7", "release 7", "event "+store.EventSleepHoldReleased, "unlock")
}

func TestReleaseHoldOfNothingRecordsNothing(t *testing.T) {
	f := newSleepFake()
	released, err := release(f)
	if err != nil {
		t.Fatal(err)
	}
	wantSame(t, released, []string{})
	f.wantCalls(t, "lock", "read 7", "release 7", "unlock")
}

func TestReleaseHoldFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(*sleepFake)
		refused sleepRefused
	}{
		{"unreadable deployment", func(f *sleepFake) { f.errs["read 7"] = errSleepDisk }, sleepRefused{kind: KindNotFound, is: errSleepDisk}},
		{"cannot sleep", func(f *sleepFake) { f.deps[7].Sleepable = false }, sleepRefused{kind: KindInvalid, code: messages.ErrorSleepNotEnabled,
			text: "sleep mode was not enabled for this deployment", params: `{"engine":"vllm"}`}},
		{"failed write", func(f *sleepFake) { f.errs["release 7"] = errSleepDisk }, sleepRefused{kind: KindInternal, is: errSleepDisk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFake()
			f.holds = []string{"a"}
			tc.edit(f)
			_, err := release(f)
			tc.refused.check(t, err)
			f.wantUntouched(t)
		})
	}
}

// The kind an order is recorded with is the scheduling history's.
func TestSleepAndWakeEventKind(t *testing.T) {
	for _, code := range []string{store.EventSleepOrdered, store.EventWakeOrdered, store.EventSleepHoldReleased} {
		if kind, ok := store.SchedulingEventKind(code); !ok || kind != store.EventKindLifecycle {
			t.Fatalf("%s is a %q entry (%v), want %q", code, kind, ok, store.EventKindLifecycle)
		}
	}
}
