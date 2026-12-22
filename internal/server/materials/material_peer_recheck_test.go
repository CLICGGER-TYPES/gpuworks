//go:build linux && dqlite

package materials

import (
	"context"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// recheckWait bounds how long, in real time, a test waits for the background
// check of the peers.
const recheckWait = 5 * time.Second

// inFlightRenewal is a worker at slow-storage's timing on a fake clock whose
// first proof succeeded at t=0 and whose next renewal, started one cadence
// later, hangs, as on a stalled shared storage, until the test ends it.
type inFlightRenewal struct {
	e     *Eligibility
	clock *materialTestClock
	base  time.Time
	asked chan time.Duration // when the peers were asked, one per check
	done  chan struct{}
}

// startInFlightRenewal answers the n-th contact check with answers[n], and
// with the last one after them. Nil answers leave the worker without a
// contact check.
func startInFlightRenewal(t *testing.T, answers []bool) *inFlightRenewal {
	t.Helper()
	timing := ProofTimingFor(storagetier.SlowStorage)
	r := &inFlightRenewal{base: time.Unix(1000, 0), asked: make(chan time.Duration, 64), done: make(chan struct{})}
	r.clock = &materialTestClock{now: r.base}
	var proofs, checks atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	r.e = NewEligibility(r.clock.Now, func(ctx context.Context) (bool, error) {
		if proofs.Add(1) == 1 {
			return true, nil
		}
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return false, ctx.Err()
	}, ReproofInterval)
	r.e.setProofTiming(timing)
	if answers != nil {
		r.e.setPeerContact(func(context.Context) bool {
			n := int(checks.Add(1)) - 1
			r.asked <- r.clock.Now().Sub(r.base)
			return answers[min(n, len(answers)-1)]
		})
	}
	r.e.setOnInvalidated(func(materialmodel.AdmissionCloseCause) {})
	if ok, err := r.e.Reprove(t.Context()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	r.clock.Advance(timing.cadence())
	go func() { defer close(r.done); _, _ = r.e.Reprove(t.Context()) }()
	<-entered
	t.Cleanup(func() {
		close(release)
		<-r.done
	})
	return r
}

// advanceTo moves the fake clock to age since the first proof.
func (r *inFlightRenewal) advanceTo(age time.Duration) {
	r.clock.Advance(r.base.Add(age).Sub(r.clock.Now()))
}

// waitAsked waits for the peers to be asked and returns when they were.
func (r *inFlightRenewal) waitAsked(t *testing.T) time.Duration {
	t.Helper()
	select {
	case at := <-r.asked:
		return at
	case <-time.After(recheckWait):
		t.Fatal("the peers were not asked while the renewal was in flight past deadline - margin")
		return 0
	}
}

// waitContactAt waits until the peers' last answer is recorded at age.
func (r *inFlightRenewal) waitContactAt(t *testing.T, age time.Duration) {
	t.Helper()
	until := time.Now().Add(recheckWait)
	for {
		r.e.mu.Lock()
		got := r.e.contactAt
		r.e.mu.Unlock()
		if got.Equal(r.base.Add(age)) {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("peers last answered at %s, want %s", got.Sub(r.base), age)
		}
		time.Sleep(time.Millisecond)
	}
}

// A renewal hangs on a stalled shared storage past the last proof's deadline
// while the peers answer. The peers are asked during the renewal from
// deadline - margin on, so the in-flight bridge keeps admission past the
// deadline; without asking, their last answer would be the last success's
// start, one window before the deadline, and admission would close there.
func TestInFlightRenewalAsksThePeers(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window, margin := timing.window(), timing.margin()
	r := startInFlightRenewal(t, []bool{true})
	ask := window - margin + time.Second
	r.advanceTo(ask)
	if !r.e.Eligible() {
		t.Fatalf("not admitted at %s, inside the lifetime", ask)
	}
	if got := r.waitAsked(t); got != ask {
		t.Fatalf("peers asked at %s, want %s", got, ask)
	}
	r.waitContactAt(t, ask)
	r.advanceTo(window + time.Second)
	if !r.e.Eligible() {
		t.Fatalf("admission closed at %s while the renewal is in flight and the peers answered at %s", window+time.Second, ask)
	}
}

// The same stall with no peer answering: asking changes nothing, and the
// bridge closes at the deadline.
func TestInFlightRenewalClosesWhenThePeersAreSilent(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window, margin := timing.window(), timing.margin()
	r := startInFlightRenewal(t, []bool{false})
	r.advanceTo(window - margin + time.Second)
	if !r.e.Eligible() {
		t.Fatal("not admitted inside the lifetime")
	}
	r.waitAsked(t)
	r.advanceTo(window + time.Second)
	if r.e.Eligible() {
		t.Fatalf("admitted at %s with no peer answering", window+time.Second)
	}
}

// Peers that answer once and then fall silent carry the bridge to one window
// past that answer and no further: the cap is when the peers last answered
// plus one window, and it stays closed after.
func TestInFlightRenewalStopsOneWindowAfterThePeersLastAnswered(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	window, margin := timing.window(), timing.margin()
	r := startInFlightRenewal(t, []bool{true, false})
	answered := window - margin + time.Second
	r.advanceTo(answered)
	if !r.e.Eligible() {
		t.Fatal("not admitted inside the lifetime")
	}
	r.waitAsked(t)
	r.waitContactAt(t, answered)
	limit := answered + window
	closed := time.Duration(0)
	for age := window + time.Second; age <= limit+3*time.Second; age += time.Second {
		r.advanceTo(age)
		admitted := r.e.Eligible()
		switch {
		case age < limit && !admitted:
			t.Fatalf("admission closed at %s, before the peers' last answer plus a window (%s)", age, limit)
		case age >= limit && admitted:
			t.Fatalf("admitted at %s, past the peers' last answer plus a window (%s)", age, limit)
		case !admitted && closed == 0:
			closed = age
		}
	}
	if closed != limit {
		t.Fatalf("admission closed at %s, want %s", closed, limit)
	}
}

// A worker without a contact check has no peers to ask: the bridge carries
// admission over unconditionally, as before.
func TestInFlightRenewalWithoutContactKeepsTheBridge(t *testing.T) {
	timing := ProofTimingFor(storagetier.SlowStorage)
	r := startInFlightRenewal(t, nil)
	r.advanceTo(timing.window() + time.Second)
	if !r.e.Eligible() {
		t.Fatal("the in-flight bridge closed admission without a contact check")
	}
}
