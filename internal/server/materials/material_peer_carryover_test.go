//go:build linux && dqlite

package materials

import (
	"context"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"sync/atomic"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// carryOverStep is how finely the timeline below is sampled.
const carryOverStep = 100 * time.Millisecond

// carryOverTimeline drives a worker at slow-storage's timing on a fake clock,
// as Run does: a first proof succeeds at t=0, every renewal after it gets no
// answer (the database has no leader) and takes the given time, and the next
// one starts a retry interval after the last one started, or right after a
// slow one ended. Readiness and admission are sampled every carryOverStep,
// also while a renewal is in flight. peers says whether the peers answer at
// a time; succeedAt, when not zero, makes the first renewal that starts at
// or after it succeed.
type carryOverTimeline struct {
	ready, admitted []bool // one sample per step
}

func runCarryOver(t *testing.T, takes time.Duration, until time.Duration, peers func(time.Duration) bool, succeedAt time.Duration) carryOverTimeline {
	t.Helper()
	timing := ProofTimingFor(storagetier.SlowStorage)
	base := time.Unix(1000, 0)
	clock := &materialTestClock{now: base}
	age := func() time.Duration { return clock.Now().Sub(base) }
	var line carryOverTimeline
	var e *Eligibility
	sample := func() {
		ready, _, _ := e.Readiness()
		line.ready = append(line.ready, ready)
		line.admitted = append(line.admitted, e.Eligible())
	}
	var first atomic.Bool
	noLeader := fmt.Errorf("grant: %w", dqlitedriver.ErrNoAvailableLeader)
	e = NewEligibility(clock.Now, func(context.Context) (bool, error) {
		if !first.Swap(true) {
			return true, nil
		}
		if succeedAt > 0 && age() >= succeedAt {
			return true, nil
		}
		// The renewal is in flight: the entry keeps asking meanwhile.
		for spent := time.Duration(0); spent < takes; spent += carryOverStep {
			clock.Advance(carryOverStep)
			sample()
		}
		return false, noLeader
	}, ReproofInterval)
	e.setProofTiming(timing)
	e.setPeerContact(func(context.Context) bool { return peers(age()) })
	e.setOnInvalidated(func(materialmodel.AdmissionCloseCause) {})
	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatal(ready, err)
	}
	next := e.interval
	for age() < until {
		if age() >= next {
			started := age()
			_, _ = e.Reprove(t.Context())
			next = max(started+e.interval, age())
			continue
		}
		clock.Advance(carryOverStep)
		sample()
	}
	return line
}

// at is the time of sample i.
func at(i int) time.Duration { return time.Duration(i+1) * carryOverStep }

// A member cut off from its peers: no peer answers, every renewal gets no
// answer. It must say proof_headroom from W - M, for longer than the entry
// needs to take it out, close at W, and never be admitted again on a renewal
// without an answer.
func TestCutOffMemberLeavesWithinTheWindowAndStaysClosed(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window, margin := timing.window(), timing.margin()
	entry := time.Duration(timing.entry.fall) * timing.entry.inter
	for _, takes := range []time.Duration{carryOverStep, timing.slowRenewal} {
		t.Run(takes.String(), func(t *testing.T) {
			line := runCarryOver(t, takes, timing.unconfirmedLimit()+window, func(time.Duration) bool { return false }, 0)
			var unready, closed time.Duration
			for i := range line.ready {
				if !line.ready[i] && unready == 0 {
					unready = at(i)
				}
				if !line.admitted[i] && closed == 0 {
					closed = at(i)
				}
				if closed > 0 && line.admitted[i] {
					t.Fatalf("admitted again at %s after closing at %s", at(i), closed)
				}
				if unready > 0 && line.ready[i] {
					t.Fatalf("ready again at %s after proof_headroom at %s", at(i), unready)
				}
			}
			if unready == 0 || unready > window-margin+carryOverStep {
				t.Fatalf("proof_headroom from %s, want by %s", unready, window-margin)
			}
			if closed == 0 || closed > window+carryOverStep {
				t.Fatalf("admission closed at %s, want by the window %s", closed, window)
			}
			if closed-unready < entry {
				t.Fatalf("proof_headroom lasted %s before admission closed, shorter than the entry's %s", closed-unready, entry)
			}
		})
	}
}

// A stall of the shared storage and a partition look the same to the proof:
// every renewal gets no answer. Only the peers' answers tell them apart. In a
// stall a renewal hangs on its grant until the grant times out, so one is in
// flight when the last proof's lifetime ends, and while the peers answer it
// carries admission over as before, up to the unconfirmed limit. With the
// same renewals and no peer answering, admission closes at the window, and so
// it does for renewals that fail fast (an unanswered renewal that ends inside
// the lifetime extends nothing, as before).
func TestPeersAnswerTellAStallFromAPartition(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	hold := timing.unconfirmedLimit() - timing.window()
	t.Run("stall", func(t *testing.T) {
		line := runCarryOver(t, timing.slowRenewal, hold, func(time.Duration) bool { return true }, 0)
		for i, admitted := range line.admitted {
			if !admitted {
				t.Fatalf("admission closed at %s during a stall the peers answered through", at(i))
			}
		}
	})
	for _, takes := range []time.Duration{carryOverStep, timing.slowRenewal} {
		t.Run("partition/"+takes.String(), func(t *testing.T) {
			line := runCarryOver(t, takes, hold, func(time.Duration) bool { return false }, 0)
			for i, admitted := range line.admitted {
				if at(i) > timing.window()+carryOverStep && admitted {
					t.Fatalf("admitted at %s, past the window %s, with no peer answering", at(i), timing.window())
				}
			}
		})
	}
}

// Peers that come back after admission expired do not reopen it through a
// renewal without an answer; a successful renewal does.
func TestExpiredProofReopensOnlyOnSuccess(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window := timing.window()
	back := window + 2*time.Second
	success := 2 * window
	line := runCarryOver(t, carryOverStep, success+timing.interval+carryOverStep, func(age time.Duration) bool { return age >= back }, success)
	reopened := time.Duration(0)
	for i, admitted := range line.admitted {
		switch {
		case at(i) > window+carryOverStep && at(i) < success && admitted:
			t.Fatalf("admitted at %s without a successful renewal (closed at %s, peers back at %s)", at(i), window, back)
		case at(i) >= success && admitted && reopened == 0:
			reopened = at(i)
		}
	}
	if reopened == 0 {
		t.Fatal("a successful renewal did not reopen admission")
	}
}

// Peers that answer throughout do not reopen an expired proof either: every
// renewal fails fast without an answer, so none extends the lifetime, and
// admission ends at the window. The renewals after it, with the peers still
// answering, keep it closed until a renewal succeeds. Only the latch an
// expiry sets holds this.
func TestExpiredProofStaysClosedWhilePeersAnswer(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window := timing.window()
	success := 2 * window
	line := runCarryOver(t, carryOverStep, success+timing.interval+carryOverStep, func(time.Duration) bool { return true }, success)
	closed, reopened := time.Duration(0), time.Duration(0)
	for i, admitted := range line.admitted {
		switch {
		case !admitted && closed == 0:
			closed = at(i)
		case closed > 0 && at(i) < success && admitted:
			t.Fatalf("admitted again at %s after closing at %s, before any success, with the peers answering", at(i), closed)
		case at(i) >= success && admitted && reopened == 0:
			reopened = at(i)
		}
	}
	if closed == 0 || closed > window+carryOverStep {
		t.Fatalf("admission closed at %s, want by the window %s", closed, window)
	}
	if reopened == 0 {
		t.Fatal("a successful renewal did not reopen admission")
	}
}
