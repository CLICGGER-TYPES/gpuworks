package automation

import (
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// A new leadership term counts idle time from its own start (e.started), even
// when the accountant still holds a LastRequest timestamp from an earlier term:
// idle yield waits one full IdleRelease() observed in this term (GWKS-833).
func TestNewTermWaitsFullIdleWindowBeforeIdleYield(t *testing.T) {
	w := newResidencyWorld()
	const a, b = 1, 2
	idle := pol(yieldpolicy.Idle) // idle_sec = 60s
	w.levels[a], w.levels[b] = idle, pol(yieldpolicy.Anytime)
	w.asleep[b] = true
	w.blocking[b] = Blocking{Holders: []Holder{{DeploymentID: a, Policy: idle, Instances: []string{"a-1"}}}}
	// LastRequest is an hour before this term began (e.g. an earlier term on the same member).
	w.activity[a] = Activity{LastRequest: t0.Add(-time.Hour)}
	w.waiters = []Waiter{{DeploymentID: b, Policy: pol(yieldpolicy.Anytime), Since: t0}}

	e, c := newResidencyEvaluator(w, t0)
	e.WithTermIdleGrace()
	e.residency(c.t)
	if len(w.yields) != 0 {
		t.Fatalf("yielded at term start with stale LastRequest: %v", w.yields)
	}
	if after, ok := e.residencyDue(); !ok || after != time.Minute {
		t.Fatalf("next look in %v (%v), want 1m (full idle window from term start)", after, ok)
	}

	c.t = t0.Add(59 * time.Second)
	e.residency(c.t)
	if len(w.yields) != 0 {
		t.Fatalf("yielded 59s into term: %v", w.yields)
	}

	c.t = t0.Add(time.Minute)
	e.residency(c.t)
	if !slices.Equal(w.yields, []string{"1 abort=false"}) {
		t.Fatalf("yields = %v, want A to yield once a full 60s idle window elapsed", w.yields)
	}
	if got := w.eventsFor(a); !slices.Equal(got, []string{"1 AUTO_SLEEP preempt/idle"}) {
		t.Fatalf("events = %v", got)
	}
}

// On a cluster member, time-slice rotation (ReasonTurn) waits one full
// IdleRelease() window from term start before rotating a holder whose turn
// began before failover — whether unfinished is "wait" or "abort" — so streams
// still running on the previous leader's retired data lane are not cut (GWKS-833).
func TestClusterTermWaitsFullIdleWindowBeforeTimeSliceRotation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unfinished string
	}{
		{"unfinished=wait", yieldpolicy.UnfinishedWait},
		{"unfinished=abort", yieldpolicy.UnfinishedAbort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newResidencyWorld()
			const a, b = 1, 2
			slice := pol(yieldpolicy.TimeSlice) // idle_sec=30s, max_serve_sec=120s
			slice.Unfinished = tc.unfinished
			if tc.unfinished == yieldpolicy.UnfinishedAbort {
				slice.UnfinishedWaitSec = 0
			}
			w.levels[a], w.levels[b] = slice, pol(yieldpolicy.TimeSlice)
			w.asleep[b] = true
			w.blocking[b] = Blocking{Holders: []Holder{{DeploymentID: a, Policy: slice, Instances: []string{"a-1"}}}}
			// A's turn started 119s before failover at t0; its 120s turn expires at t0+1s.
			w.awake[a] = t0.Add(-119 * time.Second)
			w.waiters = []Waiter{{DeploymentID: b, Policy: pol(yieldpolicy.TimeSlice), Since: t0.Add(time.Second)}}

			e, c := restarted(w, t0)
			e.WithTermIdleGrace()

			// At t0+1s, A's turn has expired according to instance events,
			// but this term has only observed 1s (< 30s idle window).
			c.t = t0.Add(time.Second)
			e.residency(c.t)
			if len(w.yields) != 0 || len(w.drains) != 0 {
				t.Fatalf("rotated at t0+1s before term idle window: yields=%v drains=%v", w.yields, w.drains)
			}
			if after, ok := e.residencyDue(); !ok || after != 29*time.Second {
				t.Fatalf("next look in %v (%v), want 29s (until t0+30s)", after, ok)
			}

			c.t = t0.Add(29 * time.Second)
			e.residency(c.t)
			if len(w.yields) != 0 || len(w.drains) != 0 {
				t.Fatalf("rotated at t0+29s before term idle window: yields=%v drains=%v", w.yields, w.drains)
			}

			// At t0+30s, one full idle window has elapsed since term start: A yields.
			c.t = t0.Add(30 * time.Second)
			e.residency(c.t)
			if !slices.Equal(w.yields, []string{"1 abort=false"}) {
				t.Fatalf("yields at t0+30s = %v, want A to yield after full idle window", w.yields)
			}
		})
	}

	t.Run("busy on new leader still waits until term idle window then rotates", func(t *testing.T) {
		w := newResidencyWorld()
		const a, b = 1, 2
		slice := pol(yieldpolicy.TimeSlice) // idle_sec=30s, max_serve_sec=120s, unfinished=wait (30s)
		w.levels[a], w.levels[b] = slice, pol(yieldpolicy.TimeSlice)
		w.asleep[b] = true
		w.blocking[b] = Blocking{Holders: []Holder{{DeploymentID: a, Policy: slice, Instances: []string{"a-1"}}}}
		w.awake[a] = t0.Add(-119 * time.Second)
		w.activity[a] = Activity{InFlight: 1, LastRequest: t0.Add(20 * time.Second)}
		w.inFlight["a-1"] = 1
		w.waiters = []Waiter{{DeploymentID: b, Policy: pol(yieldpolicy.TimeSlice), Since: t0.Add(time.Second)}}

		e, c := restarted(w, t0)
		e.WithTermIdleGrace()

		c.t = t0.Add(20 * time.Second)
		e.residency(c.t)
		if len(w.yields) != 0 || len(w.drains) != 0 {
			t.Fatalf("rotated at t0+20s: yields=%v drains=%v", w.yields, w.drains)
		}

		// Once t0+30s passes, ReasonTurn fires and drains the new leader's in-flight request.
		c.t = t0.Add(30 * time.Second)
		e.residency(c.t)
		if !slices.Equal(w.drains, []string{"1 a-1 true"}) || len(w.yields) != 0 {
			t.Fatalf("at t0+30s: drains=%v yields=%v, want drain started for ReasonTurn", w.drains, w.yields)
		}
	})
}

// Overlap correction on a cluster member likewise waits one full IdleRelease()
// window from term start before acting on ReasonTurn (GWKS-833).
func TestClusterTermWaitsFullIdleWindowBeforeOverlapRotation(t *testing.T) {
	w := newResidencyWorld()
	const a, b = 2, 1
	w.levels[a], w.levels[b] = pol(yieldpolicy.TimeSlice), pol(yieldpolicy.TimeSlice) // idle_sec=30s
	w.awake[a], w.awake[b] = t0.Add(-200*time.Second), t0.Add(-10*time.Second)
	w.overlaps = []Overlap{overlapOf(w, b, a)}

	e, c := restarted(w, t0)
	e.WithTermIdleGrace()

	e.Tick()
	if len(w.yields) != 0 {
		t.Fatalf("overlap rotated at term start: %v", w.yields)
	}
	if after, ok := e.residencyDue(); !ok || after != 30*time.Second {
		t.Fatalf("next overlap look in %v (%v), want 30s", after, ok)
	}

	c.t = t0.Add(29 * time.Second)
	e.due(c.t)
	if len(w.yields) != 0 {
		t.Fatalf("overlap rotated at t0+29s: %v", w.yields)
	}

	c.t = t0.Add(30 * time.Second)
	e.due(c.t)
	if !slices.Equal(w.yields, []string{"2 abort=false"}) {
		t.Fatalf("yields at t0+30s = %v, want overlap corrected after term idle window", w.yields)
	}
}

// On a cluster member, a wait-mode drain (e.g. higher-rank preemption of a
// holder with unfinished="wait") does not trust InstancesInFlight == 0 to skip
// or finish draining early before the term idle window has elapsed (GWKS-833).
// Explicit unfinished="abort" preemption is not idle-based and acts at once.
func TestClusterTermDoesNotSkipOrEndResidencyDrainEarlyOnZeroInFlight(t *testing.T) {
	t.Run("wait drain holds through full term idle window when in-flight is zero", func(t *testing.T) {
		p := pol(yieldpolicy.Anytime) // idle_sec=30s
		p.Unfinished, p.UnfinishedWaitSec = yieldpolicy.UnfinishedWait, 45
		w, e, c := holderWorld(p, 0)
		e.WithTermIdleGrace()

		c.t = t0.Add(time.Second)
		e.residency(c.t)
		if !slices.Equal(w.drains, []string{"1 h-1 true"}) || len(w.yields) != 0 {
			t.Fatalf("at t0+1s: drains=%v yields=%v, want drain started despite zero in-flight", w.drains, w.yields)
		}
		if after, ok := e.residencyDue(); !ok || after != 29*time.Second {
			t.Fatalf("next look in %v (%v), want 29s (until t0+30s)", after, ok)
		}

		c.t = t0.Add(29 * time.Second)
		e.residency(c.t)
		if len(w.yields) != 0 {
			t.Fatalf("ended drain early at t0+29s: yields=%v", w.yields)
		}

		c.t = t0.Add(30 * time.Second)
		e.residency(c.t)
		if !slices.Equal(w.yields, []string{"1 abort=false"}) || !slices.Equal(w.drains, []string{"1 h-1 true", "1 h-1 false"}) {
			t.Fatalf("at t0+30s: yields=%v drains=%v, want clean sleep after term idle window", w.yields, w.drains)
		}
	})

	t.Run("wait drain still respects UnfinishedWaitSec when shorter than IdleSec", func(t *testing.T) {
		p := pol(yieldpolicy.Anytime)
		p.IdleSec = 60
		p.Unfinished, p.UnfinishedWaitSec = yieldpolicy.UnfinishedWait, 20
		w, e, c := holderWorld(p, 0)
		e.WithTermIdleGrace()

		c.t = t0.Add(time.Second)
		e.residency(c.t)
		if !slices.Equal(w.drains, []string{"1 h-1 true"}) || len(w.yields) != 0 {
			t.Fatalf("at t0+1s: drains=%v yields=%v", w.drains, w.yields)
		}
		c.t = t0.Add(20 * time.Second)
		e.residency(c.t)
		if len(w.yields) != 0 {
			t.Fatalf("ended before UnfinishedWaitSec (20s): yields=%v", w.yields)
		}
		c.t = t0.Add(21 * time.Second)
		e.residency(c.t)
		if !slices.Equal(w.yields, []string{"1 abort=false"}) || !slices.Equal(w.drains, []string{"1 h-1 true", "1 h-1 false"}) {
			t.Fatalf("at t0+21s (20s drained): yields=%v drains=%v", w.yields, w.drains)
		}
	})

	t.Run("explicit abort preemption is not delayed", func(t *testing.T) {
		w, e, c := holderWorld(pol(yieldpolicy.Anytime), 0) // unfinished=abort
		e.WithTermIdleGrace()
		c.t = t0.Add(time.Second)
		e.residency(c.t)
		if !slices.Equal(w.yields, []string{"1 abort=true"}) || len(w.drains) != 0 {
			t.Fatalf("abort preemption delayed: yields=%v drains=%v", w.yields, w.drains)
		}
	})

	t.Run("steady state past term idle window sleeps at once when zero in-flight", func(t *testing.T) {
		p := pol(yieldpolicy.Anytime) // idle_sec=30s
		p.Unfinished, p.UnfinishedWaitSec = yieldpolicy.UnfinishedWait, 45
		w, e, c := holderWorld(p, 0)
		e.WithTermIdleGrace()

		c.t = t0.Add(30 * time.Second)
		e.residency(c.t)
		if !slices.Equal(w.yields, []string{"1 abort=false"}) || len(w.drains) != 0 {
			t.Fatalf("steady state drained unnecessarily: yields=%v drains=%v", w.yields, w.drains)
		}
	})
}
