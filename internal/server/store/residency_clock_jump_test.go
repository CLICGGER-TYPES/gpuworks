package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

func assertNoSimultaneousAwake(t *testing.T, label string, a, b []ResidencySegment) {
	t.Helper()
	for _, sa := range a {
		if sa.State != ResidencyAwake {
			continue
		}
		for _, sb := range b {
			if sb.State != ResidencyAwake {
				continue
			}
			overlapStart := sa.From
			if sb.From.After(overlapStart) {
				overlapStart = sb.From
			}
			overlapEnd := sa.To
			if sb.To.Before(overlapEnd) {
				overlapEnd = sb.To
			}
			if overlapEnd.After(overlapStart) {
				t.Fatalf("%s: simultaneous awake overlap [%s, %s] between %s %+v and %s %+v",
					label, overlapStart.Format(time.RFC3339), overlapEnd.Format(time.RFC3339), sa.Instance, sa, sb.Instance, sb)
			}
		}
	}
}

func stateAtEnd(segs []ResidencySegment, to time.Time) ResidencyState {
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i].To.Equal(to) {
			return segs[i].State
		}
	}
	return ""
}

// Reproduces GWKS-989: two deployments share card 0 and alternate sleep/wake.
// The leader clock jumps +300 s forward for several rotations and is then set
// back to real time. Across the entire 300 s catch-up window the derived
// timeline must never show both deployments awake at once and must reflect the
// true residency state after rollback.
func TestResidencyTimelineAfterForwardClockJumpAndRollback(t *testing.T) {
	s, node, ids := seedResidency(t)
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }

	for _, in := range []Instance{
		{TenantID: DefaultTenantID, UUID: "alpha-0", DeploymentID: ids["alpha"], NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0]", SleepLevel: 1, CreatedAt: sec(-600)},
		{TenantID: DefaultTenantID, UUID: "beta-0", DeploymentID: ids["beta"], NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0]", SleepLevel: 0, CreatedAt: sec(-600)},
	} {
		in := in
		if err := s.DB().Create(&in).Error; err != nil {
			t.Fatal(err)
		}
	}

	running := `{"state":"running","phase":""}`
	sleepL1 := `{"result":"applied","level":1}`
	wakeL0 := `{"result":"applied","level":0}`

	// Normal baseline before clock jump: alpha awake, beta asleep.
	putEvent(t, s, "alpha-0", ids["alpha"], "state", instanceEventStatusUpdated, sec(0), running)
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(0), wakeL0)
	putEvent(t, s, "beta-0", ids["beta"], "state", instanceEventStatusUpdated, sec(0), running)
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(0), sleepL1)

	// Clock jumps +300 s forward at real t=60 s for three alternating swaps.
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(360), sleepL1)
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(360), wakeL0)

	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(420), sleepL1)
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(420), wakeL0)

	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(480), sleepL1)
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(480), wakeL0)

	// Clock jumps back to real time at t=240 s.
	// First post-rollback swap: beta sleeps, alpha wakes at real t=240 s.
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(240), sleepL1)
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(240), wakeL0)

	// Second post-rollback swap: alpha sleeps, beta wakes at real t=300 s.
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(300), sleepL1)
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(300), wakeL0)

	// Check open-ended windows at multiple points during and after the 300 s catch-up.
	from := sec(-300)
	for _, probeSec := range []int{310, 370, 430, 500} {
		to := sec(probeSec)
		insts, events, err := s.ResidencyInputs([]uint{node.ID}, from)
		if err != nil {
			t.Fatal(err)
		}
		NormalizeResidencyEvents(events, to)
		byUUID := map[string][]ResidencySegment{}
		for _, inst := range insts {
			byUUID[inst.UUID] = DeriveResidency(inst, events[inst.EventsOf()], from, to)
		}
		label := fmt.Sprintf("open window to +%ds", probeSec)
		assertNoSimultaneousAwake(t, label, byUUID["alpha-0"], byUUID["beta-0"])
		if got := stateAtEnd(byUUID["alpha-0"], to); got != ResidencyAsleep {
			t.Fatalf("%s: alpha end state = %q, want asleep; segs=%+v", label, got, byUUID["alpha-0"])
		}
		if got := stateAtEnd(byUUID["beta-0"], to); got != ResidencyAwake {
			t.Fatalf("%s: beta end state = %q, want awake; segs=%+v", label, got, byUUID["beta-0"])
		}
	}

	// Check bounded historical windows:
	// 1. [sec(10), sec(280)] ends before the fast-clock timestamps: must include
	//    the real t=240 s rollback swap (alpha awake, beta asleep).
	// 2. [sec(10), sec(400)] has until inside the +300 s forward clock jump
	//    (between fast-clock sec(360) and sec(420)): must include both post-rollback
	//    swaps through sec(300) (alpha asleep, beta awake), both when sec(300) is
	//    still the newest row and after a later real-time event arrives at sec(500).
	checkBounded := func(label string, from, to time.Time, wantAlpha, wantBeta ResidencyState) {
		t.Helper()
		insts, events, err := s.ResidencyInputsBetween([]uint{node.ID}, from, to)
		if err != nil {
			t.Fatal(err)
		}
		byUUID := map[string][]ResidencySegment{}
		for _, inst := range insts {
			byUUID[inst.UUID] = DeriveResidency(inst, events[inst.EventsOf()], from, to)
		}
		assertNoSimultaneousAwake(t, label, byUUID["alpha-0"], byUUID["beta-0"])
		if got := stateAtEnd(byUUID["alpha-0"], to); got != wantAlpha {
			t.Fatalf("%s: alpha end state = %q, want %q; segs=%+v", label, got, wantAlpha, byUUID["alpha-0"])
		}
		if got := stateAtEnd(byUUID["beta-0"], to); got != wantBeta {
			t.Fatalf("%s: beta end state = %q, want %q; segs=%+v", label, got, wantBeta, byUUID["beta-0"])
		}
	}
	checkBounded("bounded [10s,280s]", sec(10), sec(280), ResidencyAwake, ResidencyAsleep)
	checkBounded("bounded [10s,400s] during catch-up", sec(10), sec(400), ResidencyAsleep, ResidencyAwake)

	// After real time moves past the jumped timestamps (newest created_at >= 400s),
	// [sec(10), sec(400)] must still include all post-rollback events up to sec(300).
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(500), sleepL1)
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(500), wakeL0)
	checkBounded("bounded [10s,400s] after later real-time event", sec(10), sec(400), ResidencyAsleep, ResidencyAwake)

	// Verify ResidencyWindowEnd and residencyInputs query plans stay on
	// idx_instance_events_created_at with no TEMP B-TREE.
	db := s.DB()
	for name, sqlStmt := range map[string]struct {
		q    string
		args []any
	}{
		"last before":  {"SELECT created_at FROM instance_events WHERE created_at < ? ORDER BY created_at DESC, id DESC LIMIT 1", []any{sec(280).UTC()}},
		"max id near":  {"SELECT COALESCE(MAX(id), 0) FROM instance_events WHERE created_at >= ? AND created_at < ?", []any{sec(240).Add(-eventClockSkew).UTC(), sec(280).UTC()}},
		"window range": {"SELECT COALESCE(MAX(id), 0) FROM instance_events WHERE created_at >= ? AND created_at < ?", []any{sec(10).UTC(), sec(400).UTC()}},
	} {
		var plan []struct{ Detail string }
		if err := db.Raw("EXPLAIN QUERY PLAN "+sqlStmt.q, sqlStmt.args...).Scan(&plan).Error; err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var parts []string
		for _, p := range plan {
			parts = append(parts, p.Detail)
		}
		joined := strings.Join(parts, " | ")
		if !strings.Contains(joined, "idx_instance_events_created_at") || strings.Contains(joined, "TEMP B-TREE") {
			t.Fatalf("%s plan = %s, want covering idx_instance_events_created_at without TEMP B-TREE", name, joined)
		}
	}
}

// Covers the clock-jump inversion fallback in residencyInputs: when until falls
// inside a forward clock jump wider than eventClockSkew (60 s) AND a newer row
// exists at or after until, LastEventIDBefore(until) can land on the earlier
// fast-clock row (endID <= firstID). residencyInputs must recover all
// post-rollback events in [since, until).
func TestResidencyInputsBetweenRecoversClockJumpInversionWiderThanSkew(t *testing.T) {
	s, node, ids := seedResidency(t)
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }

	for _, in := range []Instance{
		{TenantID: DefaultTenantID, UUID: "alpha-0", DeploymentID: ids["alpha"], NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0]", SleepLevel: 0, CreatedAt: sec(-600)},
		{TenantID: DefaultTenantID, UUID: "beta-0", DeploymentID: ids["beta"], NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0]", SleepLevel: 1, CreatedAt: sec(-600)},
	} {
		in := in
		if err := s.DB().Create(&in).Error; err != nil {
			t.Fatal(err)
		}
	}

	running := `{"state":"running","phase":""}`
	sleepL1 := `{"result":"applied","level":1}`
	wakeL0 := `{"result":"applied","level":0}`

	// Baseline at t=0: alpha awake, beta asleep.
	putEvent(t, s, "alpha-0", ids["alpha"], "state", instanceEventStatusUpdated, sec(0), running)
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(0), wakeL0)
	putEvent(t, s, "beta-0", ids["beta"], "state", instanceEventStatusUpdated, sec(0), running)
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(0), sleepL1)

	// Clock jumps +300 s forward: swap at fast-clock sec(380) (alpha sleeps, beta wakes).
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(380), sleepL1)
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(380), wakeL0)

	// Clock rolls back to real time t=200 s (> 60 s before sec(380)): beta sleeps, alpha wakes.
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(200), sleepL1)
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(200), wakeL0)

	// Later real-time event at t=500 s (>= until=400 s), so newest.CreatedAt >= until.
	putEvent(t, s, "alpha-0", ids["alpha"], "sleep", instanceEventSleepResult, sec(500), sleepL1)
	putEvent(t, s, "beta-0", ids["beta"], "sleep", instanceEventSleepResult, sec(500), wakeL0)

	// Bounded window [sec(10), sec(400)]: LastEventIDBefore(sec(400)) lands on
	// the fast-clock row at sec(380) whose id precedes firstID (at sec(200)),
	// triggering the [since, until) inversion fallback.
	from, to := sec(10), sec(400)
	insts, events, err := s.ResidencyInputsBetween([]uint{node.ID}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	byUUID := map[string][]ResidencySegment{}
	for _, inst := range insts {
		byUUID[inst.UUID] = DeriveResidency(inst, events[inst.EventsOf()], from, to)
	}
	assertNoSimultaneousAwake(t, "bounded [10s,400s] wide inversion", byUUID["alpha-0"], byUUID["beta-0"])
	if got := stateAtEnd(byUUID["alpha-0"], to); got != ResidencyAwake {
		t.Fatalf("alpha end state = %q, want awake; segs=%+v", got, byUUID["alpha-0"])
	}
	if got := stateAtEnd(byUUID["beta-0"], to); got != ResidencyAsleep {
		t.Fatalf("beta end state = %q, want asleep; segs=%+v", got, byUUID["beta-0"])
	}
}

func TestSortObservedOrdersPersistedEventsByIDUnderClockJump(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	evs := []ObservedEvent{
		{ID: 12, At: sec(240), InstanceUUID: "a", Residency: &ResidencyEvent{ID: 12, At: sec(240), Code: instanceEventSleepResult, Result: "applied", Level: 0}},
		{ID: 0, At: sec(0), InstanceUUID: "seed"},
		{ID: 10, At: sec(480), InstanceUUID: "a", Residency: &ResidencyEvent{ID: 10, At: sec(480), Code: instanceEventSleepResult, Result: "applied", Level: 1}},
		{ID: 11, At: sec(300), InstanceUUID: "b", Residency: &ResidencyEvent{ID: 11, At: sec(300), Code: instanceEventSleepResult, Result: "applied", Level: 0}},
	}
	sortObserved(evs)
	// Seed first (0s), then instance a's id 10 clamped to 240s before id 12 (240s),
	// while independent instance b keeps its own 300s timestamp.
	wantIDs := []uint{0, 10, 12, 11}
	for i, want := range wantIDs {
		if evs[i].ID != want {
			t.Fatalf("evs[%d].ID = %d, want %d (all: %+v)", i, evs[i].ID, want, evs)
		}
	}
	if !evs[1].At.Equal(sec(240)) || evs[1].Residency == nil || !evs[1].Residency.At.Equal(sec(240)) {
		t.Fatalf("evs[1] (id=10) At = %s / %+v, want %s", evs[1].At, evs[1].Residency, sec(240))
	}
	if !evs[3].At.Equal(sec(300)) {
		t.Fatalf("independent instance b (id=11) At = %s, want %s", evs[3].At, sec(300))
	}
}

// A trailing fast-clock event on alpha (> ceiling) before alpha writes any
// post-rollback event must still be clamped to beta's causally later
// post-rollback event so alpha and beta never show simultaneous awake.
func TestNormalizeResidencyEventsClampsTrailingFutureEventAcrossInstances(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	events := map[string][]ResidencyEvent{
		"alpha": {
			ev(1, instanceEventStatusUpdated, sec(0), proto.InstRunning, "", 0, ""),
			ev(2, instanceEventSleepResult, sec(0), "", "", 0, "applied"),
			ev(7, instanceEventSleepResult, sec(480), "", "", 1, "applied"), // fast clock > to (250s)
		},
		"beta": {
			ev(3, instanceEventStatusUpdated, sec(0), proto.InstRunning, "", 0, ""),
			ev(4, instanceEventSleepResult, sec(0), "", "", 1, "applied"),
			ev(8, instanceEventSleepResult, sec(240), "", "", 0, "applied"), // post-rollback <= to (250s)
		},
	}
	to := sec(250)
	NormalizeResidencyEvents(events, to)
	alphaSegs := DeriveResidency(ResidencyInstance{UUID: "alpha", DeploymentID: 1, Live: true, Start: sec(-60)}, events["alpha"], sec(0), to)
	betaSegs := DeriveResidency(ResidencyInstance{UUID: "beta", DeploymentID: 2, Live: true, Start: sec(-60)}, events["beta"], sec(0), to)
	assertNoSimultaneousAwake(t, "trailing future event", alphaSegs, betaSegs)
	if got := stateAtEnd(alphaSegs, to); got != ResidencyAsleep {
		t.Fatalf("alpha end state = %q, want asleep; segs=%+v", got, alphaSegs)
	}
	if got := stateAtEnd(betaSegs, to); got != ResidencyAwake {
		t.Fatalf("beta end state = %q, want awake; segs=%+v", got, betaSegs)
	}
}
