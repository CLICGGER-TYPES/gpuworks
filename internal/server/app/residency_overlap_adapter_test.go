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
	if !slices.Equal(rec.codes, []string{automation.EventResidencyOverlap, automation.EventAutoSleep}) {
		t.Fatalf("recorded %v", rec.codes)
	}
	if p := rec.params[0]; p["for_deployment"] != dep.ID || p["gpu"] != 0 {
		t.Fatalf("overlap params = %v", p)
	}
	if p := rec.params[1]; p["overlap"] != true || p["for_deployment"] != dep.ID || p["reason"] != string(yieldpolicy.ReasonRank) {
		t.Fatalf("sleep params = %v", p)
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
