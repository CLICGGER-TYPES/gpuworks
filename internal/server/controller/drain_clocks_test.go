package controller

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// of is a copy of dep's clocks, nil when it has none.
func (d *drainClocks) of(dep uint) map[string]time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.byDep[dep])
}

// startedAt moves the clock of an instance already seen draining.
func (d *drainClocks) startedAt(dep uint, instance string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byDep[dep][instance] = at
}

// An instance is removed after drainMin when idle, or after drainMax however
// busy; the first sight only starts its clock.
func TestDrainClocksBounds(t *testing.T) {
	start := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	busy := map[string]bool{"busy": true}
	isBusy := func(uuid string) bool { return busy[uuid] }
	var d drainClocks
	both := []string{"idle", "busy"}
	for _, step := range []struct {
		at      time.Duration
		ready   []string
		waiting bool
	}{
		{0, nil, true},
		{drainMin - time.Nanosecond, nil, true},
		{drainMin, []string{"idle"}, true},
		{drainMax - time.Nanosecond, nil, true},
		{drainMax, []string{"busy"}, false},
	} {
		ready, waiting := d.advance(1, both, start.Add(step.at), isBusy)
		if len(ready) != len(step.ready) || waiting != step.waiting {
			t.Fatalf("at %s: ready %v, waiting %v; want %v, %v", step.at, ready, waiting, step.ready, step.waiting)
		}
		for _, uuid := range step.ready {
			if !ready[uuid] {
				t.Fatalf("at %s: %s not ready (%v)", step.at, uuid, ready)
			}
			both = removeString(both, uuid)
		}
	}
	if d.of(1) != nil {
		t.Fatalf("clocks left after every instance drained: %v", d.of(1))
	}
}

func removeString(list []string, s string) []string {
	out := list[:0:0]
	for _, v := range list {
		if v != s {
			out = append(out, v)
		}
	}
	return out
}

// drainedUnits returns the ready instances in the order it was given them,
// each as often as it was given.
func TestDrainedUnitsKeepTheirOrder(t *testing.T) {
	start := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	c := New(nil, nil, nil)
	c.now = func() time.Time { return start }
	draining := []store.Instance{{UUID: "c"}, {UUID: "a"}, {UUID: "b"}, {UUID: "a"}}
	if got := c.drainedUnits(1, draining); len(got) != 0 {
		t.Fatalf("removed on first sight: %v", got)
	}
	c.now = func() time.Time { return start.Add(drainMin) }
	got := c.drainedUnits(1, draining)
	var order []string
	for _, inst := range got {
		order = append(order, inst.UUID)
	}
	if strings.Join(order, ",") != "c,a,b,a" {
		t.Fatalf("drained %v, want c,a,b,a", order)
	}
}

type staticDrainProbe map[string]int

func (p staticDrainProbe) InFlight(uuid string) int { return p[uuid] }

// On a cluster member, a new leadership term waits a full term idle window
// from watchingSince before trusting zero gateway in-flight work as idle for
// draining instances (GWKS-833).
func TestTermDrainIdleWindowHoldsDrainingInstancesUntilFullWindow(t *testing.T) {
	start := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	now := start
	c := New(nil, nil, nil)
	c.now = func() time.Time { return now }
	c.watchingSince = start
	c.Configure(WithInstanceViews(WithTermDrainIdleWindow(staticDrainProbe{}, DefaultTermDrainIdleWindow), nil))

	draining := []store.Instance{{UUID: "inst-1"}}
	// First sight starts the clock.
	if got := c.drainedUnits(1, draining); len(got) != 0 {
		t.Fatalf("removed on first sight: %v", got)
	}
	// Past drainMin (3s), InFlight is 0, but still inside the 60s term idle window.
	now = start.Add(drainMin)
	if got := c.drainedUnits(1, draining); len(got) != 0 {
		t.Fatalf("removed at drainMin (%s) inside term idle window: %v", drainMin, got)
	}
	now = start.Add(DefaultTermDrainIdleWindow - time.Second)
	if got := c.drainedUnits(1, draining); len(got) != 0 {
		t.Fatalf("removed 1s before term idle window ended: %v", got)
	}
	// Once the full 60s window elapses, zero in-flight counts as idle.
	now = start.Add(DefaultTermDrainIdleWindow)
	if got := c.drainedUnits(1, draining); len(got) != 1 || got[0].UUID != "inst-1" {
		t.Fatalf("at term idle window end: drained = %v, want [inst-1]", got)
	}

	// Steady state past the window: a new draining instance removes after drainMin alone.
	now = start.Add(DefaultTermDrainIdleWindow + 10*time.Second)
	second := []store.Instance{{UUID: "inst-2"}}
	if got := c.drainedUnits(1, second); len(got) != 0 {
		t.Fatalf("steady state removed on first sight: %v", got)
	}
	now = now.Add(drainMin)
	if got := c.drainedUnits(1, second); len(got) != 1 || got[0].UUID != "inst-2" {
		t.Fatalf("steady state after drainMin: drained = %v, want [inst-2]", got)
	}

	// A new leadership term (Run) resets watchingSince and waits a fresh full window.
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c.store = st
	term2 := start.Add(10 * time.Minute)
	now = term2
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Run(ctx)

	third := []store.Instance{{UUID: "inst-3"}}
	if got := c.drainedUnits(1, third); len(got) != 0 {
		t.Fatalf("term 2 removed on first sight: %v", got)
	}
	now = term2.Add(DefaultTermDrainIdleWindow - time.Second)
	if got := c.drainedUnits(1, third); len(got) != 0 {
		t.Fatalf("term 2 removed before its own idle window: %v", got)
	}
	now = term2.Add(DefaultTermDrainIdleWindow)
	if got := c.drainedUnits(1, third); len(got) != 1 || got[0].UUID != "inst-3" {
		t.Fatalf("term 2 at idle window end: drained = %v, want [inst-3]", got)
	}
}
