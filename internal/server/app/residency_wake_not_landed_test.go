package app

import (
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// batchWaking puts the bothAwake fixture's batch through a wake that has not
// landed: ordered asleep at L1 and landed, then ordered awake ago, its engine
// still reporting L1.
func batchWaking(t *testing.T, st *store.Store, batch *store.Deployment, ago time.Duration) *store.InstanceEvent {
	t.Helper()
	if err := st.OrderInstancesSleep(batch.ID, []string{"batch-1"}, proto.SleepLevelL1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	report(t, st, "batch-1", proto.SleepLevelL1)
	if err := st.OrderInstancesSleep(batch.ID, []string{"batch-1"}, 0, ""); err != nil {
		t.Fatal(err)
	}
	ev := &store.InstanceEvent{DeploymentID: batch.ID, Kind: store.EventKindLifecycle, Code: store.EventWakeOrdered,
		Data: `{"instances":["batch-1"]}`, CreatedAt: time.Now().UTC().Add(-ago)}
	if err := st.DB().Create(ev).Error; err != nil {
		t.Fatal(err)
	}
	return ev
}

// seenWakingFor makes the server behind orders have seen uuid's wake in
// flight for the last ago, looking again every few minutes as the arbiter
// does: how long the guard holds it counts from that first sighting when the
// timeline does not place its order.
func seenWakingFor(orders *lifecycle.Orders, depID uint, uuid string, ago time.Duration) {
	now := time.Now()
	for at := now.Add(-ago); !at.After(now); at = at.Add(4 * time.Minute) {
		orders.Sightings().Sighted(depID, uuid, at)
	}
}

// GWKS-979 with a wake that never lands: the guard holds the waking replica
// only within planning.WakeLandingLimit. While it does, the overlap look
// waits for it; once the limit passes it no longer reads as waking, and the
// look corrects the card by the yield policies - the two are not left awake
// together.
func TestAnOverlapWithAWakeNotLandedIsCorrectedOnceTheLimitPasses(t *testing.T) {
	res, rec, st, dep, batch := bothAwake(t, 16<<30)
	// Whichever is the holder gives way to the other at once: the policies
	// rank them so, and this case is about the bound, not the turn.
	for id, yield := range map[uint]string{dep.ID: yieldpolicy.Anytime, batch.ID: yieldpolicy.TimeSlice} {
		p, _ := yieldpolicy.Parse(yield, yieldpolicy.Overrides{})
		if err := st.SetDeploymentYieldPolicy(id, p); err != nil {
			t.Fatal(err)
		}
	}
	ev := batchWaking(t, st, batch, time.Minute)
	e := automation.New(rec, rec, rec.log).WithResidency(res, res)
	e.Tick()
	if got := awakeOnTheCard(t, st); len(got) != 2 {
		t.Fatalf("awake within the limit = %v, want both while batch's wake may still land", got)
	}

	// The limit passes from its order with the wake still not landed.
	if err := st.DB().Model(ev).Update("created_at", time.Now().UTC().Add(-planning.WakeLandingLimit-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	overlaps, err := res.Overlaps(nil)
	if err != nil || len(overlaps) != 1 || overlaps[0].Holders[0].Waking || overlaps[0].Holders[1].Waking {
		t.Fatalf("overlaps past the limit = %+v err=%v, want the card with no member waking", overlaps, err)
	}
	e.Tick()
	if got := awakeOnTheCard(t, st); len(got) != 1 {
		t.Fatalf("awake past the limit = %v, want the card corrected (recorded %v %v, overlaps %+v)", got, rec.codes, rec.params, overlaps)
	}
	// Whatever the late report says, the card is not read as overlapping.
	report(t, st, "batch-1", 0)
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 0 {
		t.Fatalf("overlaps after the correction = %+v err=%v", overlaps, err)
	}
}

// The waking replica's own sleep goes ahead once the limit passes: the yield
// that would have been held back puts it to sleep and records
// WAKE_NOT_LANDED, and a wake landing late leaves no overlap behind.
func TestAYieldOfAWakeNotLandedGoesAheadPastTheLimit(t *testing.T) {
	res, _, st, _, batch := bothAwake(t, 16<<30)
	ev := batchWaking(t, st, batch, time.Minute)
	if _, err := res.Yield(batch.ID, []string{"batch-1"}, false, nil); err == nil || intentOf(t, st, "batch-1") != 0 {
		t.Fatalf("yield within the limit: err %v intent %d, want refused", err, intentOf(t, st, "batch-1"))
	}
	if err := st.DB().Model(ev).Update("created_at", time.Now().UTC().Add(-planning.WakeLandingLimit-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	seenWakingFor(res.orders, batch.ID, "batch-1", planning.WakeLandingLimit+time.Minute)
	level, err := res.Yield(batch.ID, []string{"batch-1"}, false, nil)
	if err != nil || intentOf(t, st, "batch-1") != level {
		t.Fatalf("yield past the limit: level %d err %v intent %d", level, err, intentOf(t, st, "batch-1"))
	}
	if events, _ := st.DeploymentEventsByCode(batch.ID, []string{planning.EventWakeNotLanded}, 10); len(events) != 1 {
		t.Fatalf("WAKE_NOT_LANDED events = %v, want one", events)
	}
	report(t, st, "batch-1", 0)
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 0 {
		t.Fatalf("overlaps once the late wake landed = %+v err=%v, want none", overlaps, err)
	}
	if got := awakeOnTheCard(t, st); len(got) != 1 || got[0] != "auto-1" {
		t.Fatalf("awake = %v, want auto alone", got)
	}
}

// A wake whose entry was lost - written apart from its order, as before the
// two went into one transaction, and dropped when the term ended or the
// insert failed in between - is not read as past the limit. The next term
// (a server with no sightings yet) holds the waking replica back; once it
// has seen the wake in flight for the limit, the sleep goes ahead with one
// WAKE_NOT_LANDED, which cannot say how long ago the wake was ordered, and
// a wake landing late leaves the card with one deployment awake (GWKS-979).
func TestAWakeWhoseEntryWasLostIsHeldBackByTheNextTermThenGoesAheadPastTheLimit(t *testing.T) {
	res, _, st, _, batch := bothAwake(t, 16<<30)
	ev := batchWaking(t, st, batch, time.Minute)
	if err := st.DB().Delete(ev).Error; err != nil {
		t.Fatal(err)
	}
	res.orders = &lifecycle.Orders{}
	if _, err := res.Yield(batch.ID, []string{"batch-1"}, false, nil); err == nil || intentOf(t, st, "batch-1") != 0 {
		t.Fatalf("the next term's yield of a wake with no entry: err %v intent %d, want it held back", err, intentOf(t, st, "batch-1"))
	}
	if events, _ := st.DeploymentEventsByCode(batch.ID, []string{planning.EventWakeNotLanded}, 10); len(events) != 0 {
		t.Fatalf("WAKE_NOT_LANDED %v before the limit passed", events)
	}
	seenWakingFor(res.orders, batch.ID, "batch-1", planning.WakeLandingLimit+time.Minute)
	level, err := res.Yield(batch.ID, []string{"batch-1"}, false, nil)
	if err != nil || level == 0 || intentOf(t, st, "batch-1") != level {
		t.Fatalf("yield seen waking past the limit: level %d err %v intent %d", level, err, intentOf(t, st, "batch-1"))
	}
	events, err := st.DeploymentEventsByCode(batch.ID, []string{planning.EventWakeNotLanded}, 10)
	if err != nil || len(events) != 1 || strings.Contains(events[0].Data, "waited_sec") {
		t.Fatalf("WAKE_NOT_LANDED events = %+v err %v, want one without waited_sec", events, err)
	}
	report(t, st, "batch-1", 0)
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 0 {
		t.Fatalf("overlaps once the late wake landed = %+v err=%v, want none", overlaps, err)
	}
	if got := awakeOnTheCard(t, st); len(got) != 1 || got[0] != "auto-1" {
		t.Fatalf("awake = %v, want auto alone", got)
	}
}
