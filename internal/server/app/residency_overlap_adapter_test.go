package app

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// recordedCodes is the automation adapter with the codes it records kept
// too: every other action is the production adapter's.
type recordedCodes struct {
	*automationAdapter
	codes  []string
	params []map[string]any
}

func (r *recordedCodes) Record(id uint, code string, params map[string]any) {
	r.codes = append(r.codes, code)
	r.params = append(r.params, params)
	r.automationAdapter.Record(id, code, params)
}

// bothAwake is the residency fixture with batch (anytime, serving since it
// was created) and auto (timeslice, woken from its sleep after that) both
// awake on its one 24 GiB card, each claiming claim of it: a state placement
// and wake admission keep from happening when the two do not fit.
func bothAwake(t *testing.T, claim int64) (*residencyAdapter, *recordedCodes, *store.Store, *store.Deployment, *store.Deployment) {
	t.Helper()
	res, auto, st, dep, batch := residencyFixture(t)
	res.now = time.Now
	auto.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	for id, yield := range map[uint]string{dep.ID: yieldpolicy.TimeSlice, batch.ID: yieldpolicy.Anytime} {
		p, _ := yieldpolicy.Parse(yield, yieldpolicy.Overrides{})
		if err := st.SetDeploymentYieldPolicy(id, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, uuid := range []string{"auto-1", "batch-1"} {
		spec, _ := json.Marshal(proto.InstanceDesiredState{UUID: uuid, DesiredState: "running", Sleepable: true, MemoryClaimBytes: claim})
		if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", uuid).Update("spec", string(spec)).Error; err != nil {
			t.Fatal(err)
		}
		report(t, st, uuid, 0)
	}
	return res, &recordedCodes{automationAdapter: auto}, st, dep, batch
}

// Two sharing deployments awake on a card that cannot hold both, and no
// request waiting for either: the arbiter finds the card through the ledger.
// batch began serving first (its instance events say so; auto's wake came
// later), so it is the holder, and it yields to auto, which ranks above it -
// with mode=wait, though batch's policy cuts requests off when it yields to a
// waiter.
func TestAnOverlapOnACardIsCorrectedWithNoOneWaiting(t *testing.T) {
	res, rec, st, dep, batch := bothAwake(t, 16<<30)
	overlaps, err := res.Overlaps(nil)
	if err != nil || len(overlaps) != 1 {
		t.Fatalf("overlaps = %+v err=%v, want the card", overlaps, err)
	}
	if o := overlaps[0]; o.GPU != 0 || len(o.Holders) != 2 || o.Holders[0].DeploymentID != dep.ID || o.Holders[1].DeploymentID != batch.ID ||
		!slices.Equal(o.Holders[1].Instances, []string{"batch-1"}) || o.Holders[1].Starting || o.Holders[1].Waking {
		t.Fatalf("overlap = %+v", o)
	}
	e := automation.New(rec, rec, rec.log).WithResidency(res, res)
	e.Tick()
	if got := awakeOnTheCard(t, st); !slices.Equal(got, []string{"auto-1"}) {
		t.Fatalf("awake after the look = %v, want [auto-1]", got)
	}
	var desired proto.InstanceDesiredState
	_ = json.Unmarshal([]byte(mustInstance(t, st, "batch-1").DesiredStateJSON), &desired)
	if desired.SleepMode != proto.SleepModeWait || mustInstance(t, st, "batch-1").SleepHeld {
		t.Fatalf("batch's sleep mode %q held %v, want wait and not held", desired.SleepMode, mustInstance(t, st, "batch-1").SleepHeld)
	}
	if !slices.Equal(rec.codes, []string{automation.EventResidencyOverlap}) {
		t.Fatalf("recorded %v", rec.codes)
	}
	if p := rec.params[0]; p["for_deployment"] != dep.ID || p["gpu"] != 0 {
		t.Fatalf("overlap params = %v", p)
	}
	sleepRows, err := st.DeploymentEventsByCode(batch.ID, []string{store.EventAutoSleep}, 10)
	if err != nil || len(sleepRows) != 1 {
		t.Fatalf("AUTO_SLEEP rows = %+v err=%v, want 1", sleepRows, err)
	}
	var sleepParams map[string]any
	if err := json.Unmarshal([]byte(sleepRows[0].Data), &sleepParams); err != nil {
		t.Fatal(err)
	}
	if sleepParams["overlap"] != true || sleepParams["for_deployment"] != float64(dep.ID) || sleepParams["reason"] != string(yieldpolicy.ReasonRank) {
		t.Fatalf("sleep params = %v", sleepParams)
	}
	// Its sleep is ordered: the card is no longer read as an overlap,
	// landed or not.
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 0 {
		t.Fatalf("overlaps after the order = %+v err=%v", overlaps, err)
	}
}

// Two that fit together stay awake: nothing is recorded or put to sleep.
func TestDeploymentsThatFitOnACardStayAwakeTogether(t *testing.T) {
	res, rec, st, _, _ := bothAwake(t, 8<<30)
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 0 {
		t.Fatalf("overlaps = %+v err=%v, want none", overlaps, err)
	}
	e := automation.New(rec, rec, rec.log).WithResidency(res, res)
	e.Tick()
	if got := awakeOnTheCard(t, st); len(got) != 2 || len(rec.codes) != 0 {
		t.Fatalf("awake %v, recorded %v; want both awake and nothing recorded", got, rec.codes)
	}
}

// A look at the cards known to overlap reads those cards and the deployments
// then on them alone: one that came onto the card since is not seen until a
// full look.
func TestANarrowOverlapLookReadsOnlyTheKnownCardsDeployments(t *testing.T) {
	res, _, st, dep, batch := bothAwake(t, 16<<30)
	known, err := res.Overlaps(nil)
	if err != nil || len(known) != 1 {
		t.Fatalf("overlaps = %+v err=%v", known, err)
	}
	again, err := res.Overlaps(known)
	if err != nil || len(again) != 1 || len(again[0].Holders) != 2 {
		t.Fatalf("narrow look = %+v err=%v, want the same card", again, err)
	}
	elsewhere := []automation.Overlap{{NodeID: known[0].NodeID, GPU: 1, Holders: known[0].Holders}}
	if got, err := res.Overlaps(elsewhere); err != nil || len(got) != 0 {
		t.Fatalf("narrow look at another card = %+v err=%v, want none", got, err)
	}
	onlyOne := []automation.Overlap{{NodeID: known[0].NodeID, GPU: 0, Holders: known[0].Holders[:1]}}
	if got, err := res.Overlaps(onlyOne); err != nil || len(got) != 0 {
		t.Fatalf("narrow look knowing only %d = %+v err=%v, want none: %d is not read", dep.ID, got, err, batch.ID)
	}
	_ = st
}

// A replica whose own wake has not landed, within planning.WakeLandingLimit,
// is told: the arbiter waits for it.
func TestAnOverlapTellsAWakeNotLanded(t *testing.T) {
	res, _, st, _, batch := bothAwake(t, 16<<30)
	if err := st.OrderInstancesSleep(batch.ID, []string{"batch-1"}, proto.SleepLevelL1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	report(t, st, "batch-1", proto.SleepLevelL1)
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 0 {
		t.Fatalf("overlaps with batch asleep = %+v err=%v, want none", overlaps, err)
	}
	if err := st.OrderInstancesSleep(batch.ID, []string{"batch-1"}, 0, ""); err != nil {
		t.Fatal(err)
	}
	// With no wake order on the timeline, missing evidence is not the limit
	// passing: it is waking for the limit from when this server first saw it
	// so, and not once it has seen it so for longer.
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 1 || !overlaps[0].Holders[1].Waking {
		t.Fatalf("overlaps with no wake order recorded = %+v err=%v, want batch waking", overlaps, err)
	}
	seenWakingFor(res.orders, batch.ID, "batch-1", planning.WakeLandingLimit+time.Minute)
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 1 || overlaps[0].Holders[1].Waking {
		t.Fatalf("overlaps with no wake order, seen waking past the limit = %+v err=%v, want batch not waking", overlaps, err)
	}
	res.orders.Sightings().Landed(batch.ID, "batch-1")
	st.AddDeploymentEventCode(batch.TenantID, batch.ID, store.EventKindLifecycle, store.EventWakeOrdered, map[string]any{"instances": []string{"batch-1"}})
	overlaps, err := res.Overlaps(nil)
	if err != nil || len(overlaps) != 1 || len(overlaps[0].Holders) != 2 || !overlaps[0].Holders[1].Waking || overlaps[0].Holders[0].Waking {
		t.Fatalf("overlaps with batch's wake in flight = %+v err=%v, want batch waking", overlaps, err)
	}
}

// A tick's look keeps the instances it read (planning.OverlapLook) and still sees
// what was written since the last one: with batch asleep the card is not
// shared; batch is woken behind the look's back and the next look finds the
// card; batch is put to sleep and the look after that finds none; and a
// deployment that stops sharing cards takes its instance out of the look.
func TestATicksLookSeesWhatWasWrittenSinceTheLastOne(t *testing.T) {
	res, _, st, dep, batch := bothAwake(t, 16<<30)
	look := func(want int, what string) []automation.Overlap {
		t.Helper()
		// A tick comes after the kept sharing deployments have aged out.
		st.Bus.PublishChange("deployment", "0", "tick")
		overlaps, err := res.Overlaps(nil)
		if err != nil || len(overlaps) != want {
			t.Fatalf("%s: overlaps = %+v err=%v, want %d", what, overlaps, err, want)
		}
		return overlaps
	}
	look(1, "both awake")
	look(1, "nothing written")
	if err := st.OrderInstancesSleep(batch.ID, []string{"batch-1"}, 2, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	look(0, "batch ordered asleep")
	report(t, st, "batch-1", 2)
	look(0, "batch asleep")
	// Ordered awake again, its engine still reporting the sleep level.
	if err := st.OrderInstancesSleep(batch.ID, []string{"batch-1"}, 0, ""); err != nil {
		t.Fatal(err)
	}
	if o := look(1, "batch's wake ordered"); len(o[0].Holders) != 2 || o[0].Holders[0].DeploymentID != dep.ID || o[0].Holders[1].DeploymentID != batch.ID {
		t.Fatalf("overlap = %+v", o[0])
	}
	report(t, st, "batch-1", 0)
	look(1, "batch awake")
	never, _ := yieldpolicy.Parse(yieldpolicy.Never, yieldpolicy.Overrides{})
	if err := st.SetDeploymentYieldPolicy(batch.ID, never); err != nil {
		t.Fatal(err)
	}
	look(0, "batch no longer shares cards")
	anytime, _ := yieldpolicy.Parse(yieldpolicy.Anytime, yieldpolicy.Overrides{})
	if err := st.SetDeploymentYieldPolicy(batch.ID, anytime); err != nil {
		t.Fatal(err)
	}
	look(1, "batch shares cards again")
	// A look in between, at the known card only, reads apart from what the
	// tick keeps and leaves it as it was.
	if narrow, err := res.Overlaps(look(1, "before the narrow look")); err != nil || len(narrow) != 1 {
		t.Fatalf("narrow look = %+v err=%v", narrow, err)
	}
	look(1, "after the narrow look")
}

// A tick's look that cannot read says so and keeps nothing half-read: the
// next one answers from the database again.
func TestATicksLookThatFailsIsTriedAgain(t *testing.T) {
	res, _, st, _, _ := bothAwake(t, 16<<30)
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 1 {
		t.Fatalf("overlaps = %+v err=%v", overlaps, err)
	}
	report(t, st, "batch-1", 1)
	broken := errors.New("the database is failing")
	if err := st.DB().Callback().Row().Before("gorm:row").Register("look:fail", func(tx *gorm.DB) { _ = tx.AddError(broken) }); err != nil {
		t.Fatal(err)
	}
	st.Bus.PublishChange("deployment", "0", "tick")
	if overlaps, err := res.Overlaps(nil); !errors.Is(err, broken) || overlaps != nil {
		t.Fatalf("a look over a failing database = %+v, %v", overlaps, err)
	}
	if err := st.DB().Callback().Row().Remove("look:fail"); err != nil {
		t.Fatal(err)
	}
	if overlaps, err := res.Overlaps(nil); err != nil || len(overlaps) != 1 {
		t.Fatalf("the look after = %+v err=%v", overlaps, err)
	}
}
