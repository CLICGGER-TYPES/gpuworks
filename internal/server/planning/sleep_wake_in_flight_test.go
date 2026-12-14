package planning

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// stillWaking makes uuid an instance ordered awake whose engine still
// reports L2, its wake ordered ago (none on the timeline when ago is 0).
func stillWaking(t *testing.T, st *store.Store, dep *store.Deployment, uuid string, ago time.Duration) {
	t.Helper()
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: uuid, State: proto.InstRunning, SleepLevel: 2}); err != nil {
		t.Fatal(err)
	}
	if ago == 0 {
		return
	}
	if err := st.DB().Create(&store.InstanceEvent{DeploymentID: dep.ID, Kind: store.EventKindLifecycle, Code: store.EventWakeOrdered,
		Data: `{"instances":["` + uuid + `"]}`, CreatedAt: time.Now().UTC().Add(-ago)}).Error; err != nil {
		t.Fatal(err)
	}
}

// newSightings is a server's memory of the wakes it saw in flight, the one
// lifecycle.Orders keeps.
func newSightings() WakeSightings { return new(lifecycle.Orders).Sightings() }

// seenWakingFor is a server that has seen uuid's wake in flight for the
// last ago, looking again every few minutes, as a sleep retried by the
// arbiter or a schedule does.
func seenWakingFor(depID uint, uuid string, ago time.Duration) WakeSightings {
	seen := newSightings()
	now := time.Now()
	for at := now.Add(-ago); at.Before(now); at = at.Add(4 * time.Minute) {
		seen.Sighted(depID, uuid, at)
	}
	return seen
}

func sleepIntentOf(t *testing.T, st *store.Store, uuid string) int {
	t.Helper()
	in, err := st.InstanceByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	return InstanceSleepIntent(in)
}

// wakesNotLanded are the WAKE_NOT_LANDED params on the deployment's
// timeline, as the wire carries them.
func wakesNotLanded(t *testing.T, st *store.Store, dep *store.Deployment) []map[string]any {
	t.Helper()
	rows, err := st.DeploymentEventsByCode(dep.ID, []string{EventWakeNotLanded}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, row := range rows {
		var p map[string]any
		if err := json.Unmarshal([]byte(row.Data), &p); err != nil {
			t.Fatal(err)
		}
		if row.Kind != store.EventKindAutomation {
			t.Fatalf("WAKE_NOT_LANDED kind %q", row.Kind)
		}
		out = append(out, p)
	}
	return out
}

// No sleep is ordered for an instance whose wake has not landed, within
// WakeLandingLimit: the engine's report from before the wake would make it
// read as asleep at once (ADR 0059, 2026-12-09 amendment). With it the only
// one named, every kind of order is refused with SLEEP_WAKE_IN_FLIGHT,
// waited_sec and limit_sec, and writes nothing; once the wake lands the same
// order goes through.
func TestOrderSleepRefusesAnInstanceStillWaking(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	stillWaking(t, st, dep, "residue-1", 90*time.Second)
	orders := map[string]SleepOrder{
		"an operator's held sleep of the deployment": {Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true},
		"an operator's sleep of the replica":         {Pref: yieldpolicy.LevelL1, Mode: proto.SleepModeWait, Held: true, Instances: []string{"residue-1"}, Whole: true},
		"a yield naming the instance":                {Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}, Whole: true},
		"an idle sleep of the sleepers":              {Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeWait},
	}
	seen := newSightings()
	for name, order := range orders {
		order.Sightings = seen
		orders[name] = order
		ordered, refusal, err := OrderSleep(st, dep, order, nil)
		if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight || ordered.Level != 0 {
			t.Fatalf("%s: ordered %+v refusal %+v err %v", name, ordered, refusal, err)
		}
		if got, ok := refusal.Params["instances"].([]string); !ok || !slices.Equal(got, []string{"residue-1"}) {
			t.Fatalf("%s: instances %#v", name, refusal.Params["instances"])
		}
		if waited, ok := refusal.Params["waited_sec"].(int); !ok || waited < 90 || waited > 120 {
			t.Fatalf("%s: waited_sec %#v, want the 90 s since the wake was ordered", name, refusal.Params["waited_sec"])
		}
		if refusal.Params["limit_sec"] != int(WakeLandingLimit/time.Second) {
			t.Fatalf("%s: limit_sec %#v", name, refusal.Params["limit_sec"])
		}
		if got := sleepIntentOf(t, st, "residue-1"); got != 0 {
			t.Fatalf("%s: a refused order wrote intent %d", name, got)
		}
	}
	var product *messages.ProductError
	_, refusal, _ := OrderSleep(st, dep, orders["an idle sleep of the sleepers"], nil)
	if !errors.As(refusal.Err(), &product) || product.Code() != messages.ErrorSleepWakeInFlight {
		t.Fatalf("refusal as an error = %v", refusal.Err())
	}

	// The wake lands: the same order goes through, and nothing failed.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "residue-1", State: proto.InstRunning, SleepLevel: 0}); err != nil {
		t.Fatal(err)
	}
	ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: seen}, nil)
	if err != nil || refusal != nil || ordered.Level != proto.SleepLevelL2 || sleepIntentOf(t, st, "residue-1") != proto.SleepLevelL2 {
		t.Fatalf("after the wake landed: %+v refusal %+v err %v intent %d", ordered, refusal, err, sleepIntentOf(t, st, "residue-1"))
	}
	if got := wakesNotLanded(t, st, dep); len(got) != 0 {
		t.Fatalf("WAKE_NOT_LANDED %v for a wake that landed", got)
	}
}

// A wake not landed within WakeLandingLimit of its order (of the server's
// first sighting of it in flight, when the timeline does not place the
// order) has failed: it holds nothing
// back, so the sleep goes ahead, and WAKE_NOT_LANDED is recorded once - with
// waited_sec when the timeline says when the wake was ordered, without it
// when no order is on the timeline (one older than the lookback, or written
// before the order and its entry went together).
func TestOrderSleepGoesAheadOverAWakeNotLandedWithinTheLimit(t *testing.T) {
	for name, ago := range map[string]time.Duration{"past the limit": WakeLandingLimit + time.Minute, "no order on the timeline": 0} {
		t.Run(name, func(t *testing.T) {
			st, _, dep := residueFixture(t, 40<<30, "bfloat16")
			stillWaking(t, st, dep, "residue-1", ago)
			seen := seenWakingFor(dep.ID, "residue-1", WakeLandingLimit+time.Minute)
			ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}, Whole: true, Sightings: seen}, nil)
			if err != nil || refusal != nil || len(ordered.HeldBack) != 0 || ordered.Level == 0 || sleepIntentOf(t, st, "residue-1") != ordered.Level {
				t.Fatalf("ordered %+v refusal %+v err %v intent %d", ordered, refusal, err, sleepIntentOf(t, st, "residue-1"))
			}
			got := wakesNotLanded(t, st, dep)
			if len(got) != 1 {
				t.Fatalf("WAKE_NOT_LANDED = %v, want one", got)
			}
			p := got[0]
			if !slices.Equal(anyStrings(p["instances"]), []string{"residue-1"}) || p["limit_sec"] != float64(WakeLandingLimit/time.Second) {
				t.Fatalf("WAKE_NOT_LANDED params %v", p)
			}
			waited, known := p["waited_sec"].(float64)
			if (ago != 0) != known || (known && (waited < float64(ago/time.Second) || waited > float64((ago+time.Minute)/time.Second))) {
				t.Fatalf("waited_sec %v (%v), want it only from a wake order on the timeline", p["waited_sec"], known)
			}
			// Asleep now: a later order has no failed wake to record.
			if _, _, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: seen}, nil); err != nil {
				t.Fatal(err)
			}
			if got := wakesNotLanded(t, st, dep); len(got) != 1 {
				t.Fatalf("WAKE_NOT_LANDED recorded again: %v", got)
			}
		})
	}
}

// Missing evidence is never read as the limit having passed: a wake whose
// order the timeline does not name (the entry was lost: a term ended, or a
// write failed, between the order and its entry, before the two were written
// together) is held back for the limit from the server's first sighting of
// it in flight. Once it has been seen in flight for the limit, the sleep
// goes ahead with one WAKE_NOT_LANDED. Asked without the server's sightings,
// the guard fails rather than guess.
func TestOrderSleepCountsAWakeWithNoOrderOnTheTimelineFromItsFirstSighting(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	stillWaking(t, st, dep, "residue-1", 0)
	order := SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: newSightings()}
	_, refusal, err := OrderSleep(st, dep, order, nil)
	if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight || sleepIntentOf(t, st, "residue-1") != 0 {
		t.Fatalf("first sighting: refusal %+v err %v intent %d, want SLEEP_WAKE_IN_FLIGHT and no sleep", refusal, err, sleepIntentOf(t, st, "residue-1"))
	}
	if _, ok := refusal.Params["waited_sec"]; ok {
		t.Fatalf("waited_sec %v with no wake order on the timeline", refusal.Params["waited_sec"])
	}
	if got := wakesNotLanded(t, st, dep); len(got) != 0 {
		t.Fatalf("WAKE_NOT_LANDED %v on the first sighting", got)
	}
	order.Sightings = seenWakingFor(dep.ID, "residue-1", WakeLandingLimit+time.Minute)
	ordered, refusal, err := OrderSleep(st, dep, order, nil)
	if err != nil || refusal != nil || ordered.Level != proto.SleepLevelL2 || sleepIntentOf(t, st, "residue-1") != proto.SleepLevelL2 {
		t.Fatalf("seen past the limit: %+v refusal %+v err %v", ordered, refusal, err)
	}
	if got := wakesNotLanded(t, st, dep); len(got) != 1 {
		t.Fatalf("WAKE_NOT_LANDED = %v, want one", got)
	}

	t.Run("without the server's sightings", func(t *testing.T) {
		st, _, dep := residueFixture(t, 40<<30, "bfloat16")
		stillWaking(t, st, dep, "residue-1", time.Minute)
		if _, _, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true}, nil); !errors.Is(err, errNoWakeSightings) {
			t.Fatalf("without sightings: err %v, want errNoWakeSightings", err)
		}
	})
}

// A wake the timeline places is counted from its order, however late this
// server first saw it in flight: a server that took over, or one asked for
// the first time, does not give a wake ordered past the limit another limit
// to land. The sleep goes ahead at once with one WAKE_NOT_LANDED and the
// order's waited_sec.
func TestOrderSleepCountsAWakeOnTheTimelineFromItsOrder(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	stillWaking(t, st, dep, "residue-1", WakeLandingLimit+time.Minute)
	ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: newSightings()}, nil)
	if err != nil || refusal != nil || ordered.Level != proto.SleepLevelL2 || sleepIntentOf(t, st, "residue-1") != proto.SleepLevelL2 {
		t.Fatalf("first sighting of a wake ordered past the limit: %+v refusal %+v err %v", ordered, refusal, err)
	}
	got := wakesNotLanded(t, st, dep)
	if len(got) != 1 {
		t.Fatalf("WAKE_NOT_LANDED = %v, want one", got)
	}
	if waited, ok := got[0]["waited_sec"].(float64); !ok || waited < float64((WakeLandingLimit+time.Minute)/time.Second) {
		t.Fatalf("waited_sec %v, want the time since the order", got[0]["waited_sec"])
	}
}

// wakeOrderSince is a timeline as the store reads it: it places the one
// wake order, at at, only when that is no older than the guard looks back
// (since), and none when at is zero.
type wakeOrderSince struct{ at time.Time }

func (w wakeOrderSince) LatestWakeOrderAt(_ uint, _ []string, since time.Time) (time.Time, bool, error) {
	if w.at.IsZero() || w.at.Before(since) {
		return time.Time{}, false, nil
	}
	return w.at, true, nil
}

// A sleep may ask about a waking replica seldom - an operator now and again,
// nothing else looking - with gaps longer than the limit, and longer than the
// hour the guard looks back on the timeline. None of that restarts the
// count: a wake that never lands holds a sleep back for one limit at most,
// not for good (ADR 0059 decision 8). Asked first while
// the timeline places the order, the guard counts from the order, and keeps
// counting from it once it is older than the lookback; asked about a wake
// the timeline never placed, it counts from its first sighting however long
// the gaps.
func TestAWakePastTheLimitHoldsNothingBackHoweverSeldomASleepAsks(t *testing.T) {
	in := store.Instance{UUID: "w-1", DeploymentID: 1, State: proto.InstRunning, SleepLevel: 2, DesiredStateJSON: `{"uuid":"w-1","desired_sleep":0}`}
	insts := []store.Instance{in}
	if !WakeInFlight(insts, &insts[0]) {
		t.Fatal("fixture: wake not in flight")
	}
	t0 := time.Now()
	for name, c := range map[string]struct {
		order time.Time
		asks  []time.Duration // after t0
		held  int             // how many of the first asks are held back
	}{
		"an order placed, asked every 11 minutes": {order: t0.Add(-15 * time.Minute), asks: []time.Duration{0, 11 * time.Minute, 22 * time.Minute, 33 * time.Minute}},
		// The second ask on is past the lookback.
		"an order placed, then asked a little over hourly": {order: t0.Add(-15 * time.Minute), asks: []time.Duration{0, 61 * time.Minute, 122 * time.Minute, 183 * time.Minute}},
		// First seen 55 minutes after the order, asked again once the order
		// is past the lookback but only 7 minutes after that first sighting.
		"an order placed late, then past the lookback": {order: t0.Add(-55 * time.Minute), asks: []time.Duration{0, 7 * time.Minute, 2 * time.Hour}},
		"no order placed, asked every 11 minutes":      {asks: []time.Duration{0, 11 * time.Minute, 22 * time.Minute, 33 * time.Minute}, held: 1},
		"no order placed, asked a little over hourly":  {asks: []time.Duration{0, 5 * time.Minute, 66 * time.Minute, 127 * time.Minute, 49 * time.Hour}, held: 2},
	} {
		t.Run(name, func(t *testing.T) {
			seen, timeline := newSightings(), wakeOrderSince{at: c.order}
			for i, after := range c.asks {
				now := t0.Add(after)
				held, failed, err := WakesHeldBack(timeline, seen, 1, insts, insts, now)
				if err != nil {
					t.Fatal(err)
				}
				if wantHeld := i < c.held; len(held)+len(failed) != 1 || (len(held) == 1) != wantHeld {
					t.Fatalf("ask %d at t0+%v: held %d failed %d, want held %v", i, after, len(held), len(failed), wantHeld)
				}
				// How long the wake has waited is known whenever its order
				// is, from the timeline or from the server's memory of it
				// once it is past the lookback.
				w := append(held, failed...)[0]
				if placed := !c.order.IsZero(); w.Known != placed || (placed && w.Waited != now.Sub(c.order)) {
					t.Fatalf("ask %d at t0+%v: known %v waited %v, want known %v waited %v", i, after, w.Known, w.Waited, placed, now.Sub(c.order))
				}
			}
		})
	}
}

// An edit that wakes the deployment writes its wake order on the timeline
// with it, so the guard counts that wake from the edit as from any
// other order: a sleep asked 11 minutes later goes ahead at once with one
// WAKE_NOT_LANDED and the order's waited_sec, even from a server that has
// only now seen the wake in flight.
func TestASleepCountsAWakeOrderedByAnEditFromTheEdit(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	if err := st.SetDeploymentSleep(dep.ID, proto.SleepLevelL2); err != nil {
		t.Fatal(err)
	}
	read, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	next := *read
	next.QuickParams = `{"max_model_len":4096}`
	wake := store.WakeRecord{Code: store.EventWakeOrdered}
	if _, err := st.EditDeployment(read, nil, store.DeploymentEdit{Next: &next, Apply: store.EditApplyNone, Wake: true, WakeRecord: wake}); err != nil {
		t.Fatal(err)
	}
	// The engine still reports the sleep the edit woke it from, 11 minutes on.
	stillWaking(t, st, dep, "residue-1", 0)
	if res := st.DB().Model(&store.InstanceEvent{}).Where("deployment_id = ? AND code = ?", dep.ID, store.EventWakeOrdered).
		Update("created_at", time.Now().UTC().Add(-WakeLandingLimit-time.Minute)); res.Error != nil || res.RowsAffected != 1 {
		t.Fatalf("backdate the edit's wake order: %v (%d rows)", res.Error, res.RowsAffected)
	}
	dep, _ = st.GetDeployment(dep.ID)
	ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: newSightings()}, nil)
	if err != nil || refusal != nil || ordered.Level != proto.SleepLevelL2 {
		t.Fatalf("sleep 11 minutes after the edit's wake: %+v refusal %+v err %v, want it to go ahead", ordered, refusal, err)
	}
	got := wakesNotLanded(t, st, dep)
	if len(got) != 1 {
		t.Fatalf("WAKE_NOT_LANDED = %v, want one", got)
	}
	if waited, ok := got[0]["waited_sec"].(float64); !ok || waited < float64((WakeLandingLimit+time.Minute)/time.Second) {
		t.Fatalf("waited_sec %v, want the time since the edit", got[0]["waited_sec"])
	}
}

// wakeAgainUnplaced wakes uuid again a minute ago, writing its entry, and
// then 50 newer wake entries of other instances of the deployment, so the
// timeline's page no longer places the new wake's order (a case ADR 0059
// decision 8 names). The engine still reports the sleep.
func wakeAgainUnplaced(t *testing.T, st *store.Store, dep *store.Deployment, uuid string) {
	t.Helper()
	if err := st.OrderInstancesSleep(dep.ID, []string{uuid}, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.InstanceEvent{DeploymentID: dep.ID, Kind: store.EventKindLifecycle, Code: store.EventWakeOrdered,
		Data: `{"instances":["` + uuid + `"]}`, CreatedAt: time.Now().UTC().Add(-time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if err := st.DB().Create(&store.InstanceEvent{DeploymentID: dep.ID, Kind: store.EventKindAutomation, Code: "AUTO_WAKE",
			Data: fmt.Sprintf(`{"instances":["other-%d"]}`, i), CreatedAt: time.Now().UTC().Add(-30 * time.Second)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := st.LatestWakeOrderAt(dep.ID, []string{uuid}, time.Now().Add(-time.Hour)); err != nil || ok {
		t.Fatalf("fixture: the timeline still places the new wake (err %v)", err)
	}
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	in, err := st.InstanceByUUID(uuid)
	if err != nil || !WakeInFlight(insts, in) {
		t.Fatalf("fixture: the new wake is not in flight (err %v)", err)
	}
}

// A wake that failed and was slept over is done with: a new wake of the
// instance is counted on its own, never from the earlier one's order, even
// when the timeline does not place the new order. Read from the earlier
// order, the new wake would be past its limit and a sleep would go ahead
// over a wake ordered a minute ago - GWKS-979 again. Three ways
// the earlier start could stand:
//   - this server wrote the sleep over the failed wake: the sleep drops the
//     start (OrderSleep), whether or not the earlier order is still within
//     the lookback;
//   - another server wrote it, so this one's memory still holds the earlier
//     order: within the lookback the timeline would still place that order,
//     and since it does not, the wake may have landed unseen and another
//     begun - the count starts again;
//   - another server wrote it and the earlier order is past the lookback: the
//     timeline would not place that order either, so the restart rule cannot
//     tell, and only the reset of this server's sightings when its term ends
//     or its next begins drops the earlier start. Another server
//     writes business only while this one does not lead.
func TestANewWakeIsNotCountedFromAnEarlierFailedWake(t *testing.T) {
	for name, c := range map[string]struct {
		earlier     time.Duration // how long ago the failed wake was ordered
		sleptByThis bool          // this server wrote the sleep over it
		ledAgain    bool          // this server's sightings were reset as it led again
	}{
		"slept over here, the earlier order within the lookback":                       {earlier: WakeLandingLimit + time.Minute, sleptByThis: true},
		"slept over here, the earlier order past the lookback":                         {earlier: wakeOrderLookback + 10*time.Minute, sleptByThis: true},
		"slept over by another server":                                                 {earlier: WakeLandingLimit + time.Minute},
		"slept over by another server, the earlier order past the lookback, led again": {earlier: wakeOrderLookback + 10*time.Minute, ledAgain: true},
	} {
		t.Run(name, func(t *testing.T) {
			st, _, dep := residueFixture(t, 40<<30, "bfloat16")
			stillWaking(t, st, dep, "residue-1", c.earlier)
			sightings := new(lifecycle.Orders).Sightings()
			seen := WakeSightings(sightings)
			// This server read the earlier order when the timeline placed it.
			seen.Ordered(dep.ID, "residue-1", time.Now().Add(-c.earlier))
			sleeper := seen
			if !c.sleptByThis {
				// The other server read the same order while the timeline
				// still placed it.
				sleeper = newSightings()
				sleeper.Ordered(dep.ID, "residue-1", time.Now().Add(-c.earlier))
			}
			ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}, Whole: true, Sightings: sleeper}, nil)
			if err != nil || refusal != nil || ordered.Level == 0 {
				t.Fatalf("sleep over the failed wake: %+v refusal %+v err %v, want it to go ahead", ordered, refusal, err)
			}
			wakeAgainUnplaced(t, st, dep, "residue-1")
			if c.ledAgain {
				// The other server led while it slept the wake over; this
				// one starts its new term from no sightings.
				sightings.Reset()
			}
			ordered, refusal, err = OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}, Whole: true, Sightings: seen}, nil)
			if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight {
				t.Fatalf("sleep a minute after the new wake: %+v refusal %+v err %v, want SLEEP_WAKE_IN_FLIGHT", ordered, refusal, err)
			}
			if got := wakesNotLanded(t, st, dep); len(got) != 1 {
				t.Fatalf("WAKE_NOT_LANDED = %v, want only the earlier wake's", got)
			}
		})
	}
}

// The guard drops what it holds for an instance gone from the deployment,
// so the memory holds at most one entry per live instance: a replacement
// that reuses nothing of it starts afresh, and nothing is left behind.
func TestTheGuardForgetsAnInstanceGoneFromItsDeployment(t *testing.T) {
	waking := func(uuid string) store.Instance {
		return store.Instance{UUID: uuid, DeploymentID: 1, State: proto.InstRunning, SleepLevel: 2, DesiredStateJSON: `{"uuid":"` + uuid + `","desired_sleep":0}`}
	}
	both := []store.Instance{waking("w-1"), waking("w-2")}
	var orders lifecycle.Orders
	t0 := time.Now()
	if _, _, err := WakesHeldBack(wakeOrderSince{}, orders.Sightings(), 1, both, both, t0); err != nil {
		t.Fatal(err)
	}
	left := both[:1]
	if _, _, err := WakesHeldBack(wakeOrderSince{}, orders.Sightings(), 1, left, left, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if start, _ := orders.Sightings().Sighted(1, "w-1", t0.Add(90*time.Second)); !start.Equal(t0) {
		t.Fatalf("w-1, still in the deployment, starts at %v, want its first sighting %v", start, t0)
	}
	if at := t0.Add(90 * time.Second); func() bool { start, _ := orders.Sightings().Sighted(1, "w-2", at); return !start.Equal(at) }() {
		t.Fatal("w-2 left the deployment, yet its entry was kept")
	}
	if _, _, err := WakesHeldBack(wakeOrderSince{}, orders.Sightings(), 1, nil, nil, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if orders.Sightings().Holds(1) {
		t.Fatal("a deployment with no instances left still has entries")
	}
}

func anyStrings(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		str, _ := s.(string)
		out = append(out, str)
	}
	return out
}

// A sleep of several instances holds back the ones still waking: each is held
// back with its own code and params, and the others sleep. A
// deployment-wide order then names them, so the deployment as a whole is
// not under it. A Whole order (a yield, a replica's members) sleeps all it
// names or none.
func TestOrderSleepHoldsBackOnlyTheInstancesStillWaking(t *testing.T) {
	st, node, dep := residueFixture(t, 40<<30, "bfloat16")
	if _, err := st.CreateInstance(&store.Instance{UUID: "residue-2", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0]", NNodes: 1, DesiredStateJSON: sleepSpec("residue-2", 0)}); err != nil {
		t.Fatal(err)
	}
	stillWaking(t, st, dep, "residue-1", time.Minute)

	seen := newSightings()
	whole := SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Instances: []string{"residue-1", "residue-2"}, Whole: true, Sightings: seen}
	if _, refusal, err := OrderSleep(st, dep, whole, nil); err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight {
		t.Fatalf("a whole order: refusal %+v err %v, want SLEEP_WAKE_IN_FLIGHT", refusal, err)
	}
	if sleepIntentOf(t, st, "residue-2") != 0 {
		t.Fatal("a refused whole order put residue-2 to sleep")
	}

	ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: seen}, nil)
	if err != nil || refusal != nil {
		t.Fatalf("refusal %+v err %v", refusal, err)
	}
	if ordered.Level != proto.SleepLevelL2 || !slices.Equal(ordered.Instances, []string{"residue-2"}) || len(ordered.HeldBack) != 1 {
		t.Fatalf("ordered %+v, want residue-2 asleep and residue-1 held back", ordered)
	}
	h := ordered.HeldBack[0]
	if h.Instance != "residue-1" || h.Refusal.Code != messages.ErrorSleepWakeInFlight || !slices.Equal(h.Refusal.Params["instances"].([]string), []string{"residue-1"}) ||
		h.Refusal.Params["limit_sec"] != int(WakeLandingLimit/time.Second) {
		t.Fatalf("held back %+v", h)
	}
	if sleepIntentOf(t, st, "residue-1") != 0 || sleepIntentOf(t, st, "residue-2") != proto.SleepLevelL2 {
		t.Fatalf("intents residue-1 %d residue-2 %d", sleepIntentOf(t, st, "residue-1"), sleepIntentOf(t, st, "residue-2"))
	}
	two, err := st.InstanceByUUID("residue-2")
	if err != nil || !two.SleepHeld {
		t.Fatalf("residue-2 held err %v, want the operator's hold", err)
	}
	fresh, err := st.GetDeployment(dep.ID)
	if err != nil || fresh.DesiredSleep != 0 {
		t.Fatalf("deployment sleep %+v err %v, want the deployment as a whole not under the order", fresh, err)
	}
	if got := wakesNotLanded(t, st, dep); len(got) != 0 {
		t.Fatalf("WAKE_NOT_LANDED %v for a wake within the limit", got)
	}
}
