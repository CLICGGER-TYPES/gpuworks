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

// lateRenewal is one renewal after a first success at t=0, at slow-storage's
// timing on a fake clock: it starts at the retry interval, gets no answer and
// returns at returnsAt. The peers answer during the flight at each of
// answeredAt, recorded as the background recheck records an answer, and to
// the check after the result as peersAtResult says; the background recheck
// itself hears nothing. Neither a request nor the expiry timer, which runs
// on the real clock, reads the proof in between, as when this process is not
// scheduled across the expiry: nothing but the result itself looks at it.
type lateRenewal struct {
	returnsAt     time.Duration
	answeredAt    []time.Duration
	peersAtResult bool
}

func (r lateRenewal) run(t *testing.T) (e *Eligibility, clock *materialTestClock, age func() time.Duration) {
	t.Helper()
	timing := ProofTimingFor(storagetier.SlowStorage)
	base := time.Unix(1000, 0)
	clock = &materialTestClock{now: base}
	age = func() time.Duration { return clock.Now().Sub(base) }
	var first atomic.Bool
	noLeader := fmt.Errorf("grant: %w", dqlitedriver.ErrNoAvailableLeader)
	e = NewEligibility(clock.Now, func(context.Context) (bool, error) {
		if !first.Swap(true) {
			return true, nil
		}
		for _, at := range r.answeredAt {
			clock.Advance(at - age())
			e.mu.Lock()
			e.contactAt = clock.Now()
			e.mu.Unlock()
		}
		clock.Advance(r.returnsAt - age())
		return false, noLeader
	}, ReproofInterval)
	e.setProofTiming(timing)
	e.setPeerContact(func(context.Context) bool {
		// The check after the result runs once the recheck has stopped.
		e.mu.Lock()
		afterResult := e.peerRecheck == nil
		e.mu.Unlock()
		return afterResult && r.peersAtResult
	})
	e.setOnInvalidated(func(materialmodel.AdmissionCloseCause) {})
	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatal(ready, err)
	}
	clock.Advance(e.interval)
	_, _ = e.Reprove(t.Context())
	if age() != r.returnsAt {
		t.Fatalf("renewal returned at %s, want %s", age(), r.returnsAt)
	}
	return e, clock, age
}

// A renewal whose result arrives after the last proof expired, with the
// peers silent past one window from their last answer, finds admission
// already over: had a request looked in between, the expiry would have been
// latched. Peers that answer again when the result arrives do not reopen it,
// whether the renewal returns inside its own window or outlives it; only a
// successful proof does.
func TestUnansweredResultAfterExpiryDoesNotReopen(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window, interval := timing.window(), timing.interval
	for _, tc := range []struct {
		name      string
		returnsAt time.Duration
	}{
		{"inside its window", window + interval/2},
		{"outlived its window", interval + window + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, age := lateRenewal{returnsAt: tc.returnsAt, peersAtResult: true}.run(t)
			if e.Eligible() {
				t.Fatalf("admitted at %s by an unanswered renewal after the proof expired at %s", age(), window)
			}
		})
	}
}

// A renewal that outlives its window while the peers kept answering during
// its flight, first inside the margin before the last proof's expiry as the
// background recheck asks, carries admission over, bounded by one window from
// the peers' last answer and by one window from the result: the outlived path
// takes the peers' answers as the in-flight bridge does.
func TestOutlivedRenewalIsBoundedByThePeersLastAnswer(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window, interval := timing.window(), timing.interval
	returnsAt := interval + window + time.Second
	answeredAt := returnsAt - 2*time.Second
	answers := []time.Duration{window - timing.margin(), answeredAt}
	for _, tc := range []struct {
		name          string
		peersAtResult bool
		until         time.Duration
	}{
		{"peers silent at the result", false, answeredAt + window},
		{"peers answer at the result", true, returnsAt + window},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if limit := timing.unconfirmedLimit(); tc.until > limit {
				t.Fatalf("bound %s past the unconfirmed limit %s; the case tests nothing", tc.until, limit)
			}
			e, clock, age := lateRenewal{returnsAt: returnsAt, answeredAt: answers, peersAtResult: tc.peersAtResult}.run(t)
			clock.Advance(tc.until - carryOverStep - age())
			if !e.Eligible() {
				t.Fatalf("closed at %s, before the bound %s", age(), tc.until)
			}
			clock.Advance(carryOverStep)
			if e.Eligible() {
				t.Fatalf("still admitted at %s, the bound", age())
			}
		})
	}
}

// Once admission is closed (for example after proof expiry forgot confirmed
// cluster membership), subsequent unanswered proof retries cannot carry
// admission over (ADR 0109 decision 11) and must not invoke the peer contact
// check or emit spurious membership_unconfirmed warnings (GWKS-910).
func TestClosedAdmissionSkipsPeerContactOnUnansweredRetry(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	clock := &materialTestClock{now: time.Unix(1000, 0)}
	var proveCalls, contactCalls atomic.Int32
	e := NewEligibility(clock.Now, func(context.Context) (bool, error) {
		if proveCalls.Add(1) == 1 {
			return true, nil
		}
		return false, context.DeadlineExceeded
	}, ReproofInterval)
	e.setProofTiming(timing)
	e.setPeerContact(func(context.Context) bool {
		contactCalls.Add(1)
		return true
	})
	e.setOnInvalidated(func(materialmodel.AdmissionCloseCause) {})

	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("initial proof = (%t, %v), want (true, nil)", ready, err)
	}
	// Let the initial proof expire and latch admission closed.
	clock.Advance(timing.window() + time.Second)
	if e.Eligible() {
		t.Fatal("proof should have expired")
	}
	before := contactCalls.Load()
	for range 3 {
		clock.Advance(timing.interval)
		if ready, _ := e.Reprove(t.Context()); ready {
			t.Fatal("unanswered retry reopened closed admission")
		}
	}
	if got := contactCalls.Load() - before; got != 0 {
		t.Fatalf("closed unanswered retries invoked peer contact %d times, want 0", got)
	}
}
