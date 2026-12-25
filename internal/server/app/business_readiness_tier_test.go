//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// tierReadinessGate is the closed member's gate in front of the real API
// router and a real store, as the member service installs it, with a count of
// the business reads readyz makes.
func tierReadinessGate(t *testing.T, e *materialEligibility) (*businessHandlerGate, *atomic.Int32) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "readiness.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, err := auth.NewTokenSigner("private-tier-readiness", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	hook := "test:tier-readiness-settings:" + t.Name()
	if err := st.DB().Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "settings" {
			reads.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(hook) })
	gate := newBusinessHandlerGate()
	gate.requireMaterialEligibility()
	gate.setMaterialEligibility(e)
	gate.setBusinessHandler(memberServiceHandler(api.Router(api.Deps{Store: st, AuthSigner: signer}), &App{store: st, memberState: memberState{materialEligibility: e}}, nil))
	return gate, &reads
}

// probe sends one request through the gate and reports how long the gate
// took to answer, in wall time.
func probe(gate *businessHandlerGate, path string) (*httptest.ResponseRecorder, time.Duration) {
	rec := httptest.NewRecorder()
	started := time.Now()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec, time.Since(started)
}

// readyzBound is how long a readyz answer may take here: a local SQLite read
// at most, with room for a loaded build machine. Waiting for a renewal took
// up to a retry interval (2 s) on top of the read.
const readyzBound = 2 * time.Second

func wantReadyz(t *testing.T, gate *businessHandlerGate, status int, refusal string) {
	t.Helper()
	rec, took := probe(gate, "/api/v1/readyz")
	if rec.Code != status || rec.Header().Get(businessRefusalHeader) != refusal || took > readyzBound {
		t.Fatalf("readyz %d %q after %s, want %d %q within %s", rec.Code, rec.Header().Get(businessRefusalHeader), took, status, refusal, readyzBound)
	}
}

// wantAdmitted checks that a business request reaches the API: it is not
// refused by the gate, whatever the API then answers without credentials.
func wantAdmitted(t *testing.T, gate *businessHandlerGate, admitted bool) {
	t.Helper()
	rec, _ := probe(gate, "/api/v1/nodes")
	refused := rec.Code == http.StatusServiceUnavailable && rec.Header().Get(businessRefusalHeader) != ""
	if refused == admitted {
		t.Fatalf("business request %d %q, want admitted=%v", rec.Code, rec.Header().Get(businessRefusalHeader), admitted)
	}
}

// renewal is one scripted attempt: how long it takes on the fake clock and
// what it answers.
type renewal struct {
	takes time.Duration
	ready bool
	err   error
}

// runRenewals drives the worker's own scheduling on a fake clock at a tier's
// timing, exactly as Run does: Reprove, then successRest after a success, or
// the rest of the retry interval (measured from the attempt's start) after a
// failure. check is called at the end of every renewal, just before its
// result is published, where the earlier proof has the least lifetime left.
func runRenewals(t *testing.T, timing materialProofTiming, attempts []renewal, check func(n int, e *materialEligibility)) *materialEligibility {
	t.Helper()
	clock := &materialTestClock{now: time.Unix(1000, 0)}
	var mu sync.Mutex
	current := 0
	var e *materialEligibility
	e = newMaterialEligibility(clock.Now, func(context.Context) (bool, error) {
		mu.Lock()
		n := current
		mu.Unlock()
		clock.Advance(attempts[n].takes)
		if check != nil && n > 0 {
			check(n, e)
		}
		return attempts[n].ready, attempts[n].err
	}, materialReproofInterval)
	e.SetProofTiming(timing)
	for n, attempt := range attempts {
		mu.Lock()
		current = n
		mu.Unlock()
		ready, _ := e.Reprove(t.Context())
		if ready {
			clock.Advance(e.SuccessRest())
			continue
		}
		if wait := e.Interval() - attempt.takes; wait > 0 {
			clock.Advance(wait)
		}
	}
	return e
}

// slowStorageRenewals is a long run of routine renewals at slow-storage's
// latency: each takes 0.5 s to a whole grant timeout, and every seventh one
// fails as slowly (alternately with no answer and with an answer) before a
// retry as slow succeeds.
func slowStorageRenewals(cycles int) []renewal {
	random := rand.New(rand.NewPCG(707, 1))
	slow := store.ClusterMembershipGrantTimeout
	attempts := []renewal{{time.Second, true, nil}}
	for i := 1; i <= cycles; i++ {
		if i%7 == 0 {
			err := error(context.DeadlineExceeded)
			if i%14 == 0 {
				err = errors.New("interrupted")
			}
			attempts = append(attempts, renewal{slow, false, err}, renewal{slow, true, nil})
			continue
		}
		takes := 500*time.Millisecond + time.Duration(random.Int64N(int64(slow-500*time.Millisecond)+1))
		attempts = append(attempts, renewal{takes, true, nil})
	}
	return attempts
}

// Over many cycles of routine renewals on slow storage, readiness never
// drops: neither the rule nor readyz through the gate answers
// proof_headroom, and the answer never waits for the renewal in flight.
func TestSlowStorageRenewalsNeverDropReadiness(t *testing.T) {
	timing := materialProofTimingFor(storagetier.SlowStorage)
	attempts := slowStorageRenewals(300)
	var gate *businessHandlerGate
	var reads *atomic.Int32
	checks := 0
	e := runRenewals(t, timing, attempts, func(n int, e *materialEligibility) {
		if gate == nil {
			gate, reads = tierReadinessGate(t, e)
		}
		if ready, reason, remaining := e.Readiness(); !ready {
			t.Fatalf("renewal %d (%s) ends with %s left (%s), below the %s margin", n, attempts[n].takes, remaining, reason, timing.Margin())
		}
		before := reads.Load()
		wantReadyz(t, gate, http.StatusOK, "")
		if reads.Load() != before+1 {
			t.Fatalf("readyz made %d business reads", reads.Load()-before)
		}
		checks++
	})
	if checks != len(attempts)-1 {
		t.Fatalf("checked %d of %d renewals", checks, len(attempts)-1)
	}
	if ready, _, _ := e.Readiness(); !ready {
		t.Fatal("the last renewal left no readiness")
	}

	// The same renewals at the timing every tier used to share drop below its
	// margin, and even let the proof expire: the run above is not vacuous.
	dropped := 0
	runRenewals(t, materialProofTimingFor(storagetier.Standard), attempts, func(_ int, e *materialEligibility) {
		if ready, _, _ := e.Readiness(); !ready {
			dropped++
		}
	})
	if dropped == 0 {
		t.Fatal("slow-storage renewals never crossed the standard margin; the schedule does not exercise slow storage")
	}
}

// readyz answers at once from the current state while a renewal is in
// flight, whatever the remaining lifetime; only the margin, not admission,
// changes with it.
func TestReadyzDoesNotWaitForRenewalInFlight(t *testing.T) {
	timing := materialProofTimingFor(storagetier.SlowStorage)
	clock := &materialTestClock{now: time.Unix(1000, 0)}
	var proofs atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	e := newMaterialEligibility(clock.Now, func(ctx context.Context) (bool, error) {
		switch proofs.Add(1) {
		case 1:
			return true, nil
		case 2:
			close(entered)
			select {
			case <-release:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		default:
			// Later renewals stay in flight until the test ends.
			<-ctx.Done()
			return false, ctx.Err()
		}
	}, materialReproofInterval)
	e.SetProofTiming(timing)
	outcomes := make(chan bool, 4)
	e.SetOnOutcome(func(proved bool) { outcomes <- proved })
	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatal(ready, err)
	}
	<-outcomes
	gate, reads := tierReadinessGate(t, e)
	// The renewal is due one cadence after the proof started.
	clock.Advance(timing.Cadence())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }); cancel(); <-done })
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not start the renewal")
	}

	// The renewal has run as long as a slow one may: ready, at once.
	clock.Advance(timing.SlowRenewal())
	wantReadyz(t, gate, http.StatusOK, "")
	wantAdmitted(t, gate, true)
	// A failed slow renewal and the retry interval later, still ready.
	clock.Advance(timing.SlowRenewal() + timing.Interval())
	wantReadyz(t, gate, http.StatusOK, "")
	// Inside the margin: 503 at once, before the business read, while
	// business is still admitted.
	readsBefore := reads.Load()
	clock.Advance(timing.Reserve() - 2*timing.SlowRenewal() - timing.Interval() - timing.Margin() + time.Millisecond)
	wantReadyz(t, gate, http.StatusServiceUnavailable, refusalProofHeadroom)
	if reads.Load() != readsBefore {
		t.Fatal("readyz inside the margin read the business database")
	}
	wantAdmitted(t, gate, true)
	// Past the proof's lifetime, the renewal in flight still carries
	// ordinary admission; readyz keeps saying the member is about to stop.
	clock.Advance(timing.Margin())
	wantReadyz(t, gate, http.StatusServiceUnavailable, refusalProofHeadroom)
	wantAdmitted(t, gate, true)
	if proofs.Load() != 2 {
		t.Fatalf("%d proofs ran; readyz must not start one", proofs.Load())
	}
	select {
	case <-outcomes:
		t.Fatal("the renewal completed before it was released")
	default:
	}

	// The renewal that started one reserve before the old proof ended
	// succeeds inside its own window, and readiness returns.
	releaseOnce.Do(func() { close(release) })
	select {
	case proved := <-outcomes:
		if !proved {
			t.Fatal("the renewal released inside its own window did not prove")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the renewal did not finish")
	}
	wantReadyz(t, gate, http.StatusOK, "")
}

// A member whose proof really expired answers 503 at once and refuses
// business, as it always did.
func TestReadyzAnswersExpiredProofAtOnce(t *testing.T) {
	timing := materialProofTimingFor(storagetier.SlowStorage)
	clock := &materialTestClock{now: time.Unix(1000, 0)}
	e := newMaterialEligibility(clock.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
	e.SetProofTiming(timing)
	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatal(ready, err)
	}
	gate, reads := tierReadinessGate(t, e)
	clock.Advance(timing.Window())
	wantReadyz(t, gate, http.StatusServiceUnavailable, refusalProofExpired)
	if reads.Load() != 0 {
		t.Fatal("readyz on an expired proof read the business database")
	}
	wantAdmitted(t, gate, false)
}

// When renewals keep failing, readiness turns 503 one margin before
// admission closes, and not before: the entry takes the member out while it
// still serves.
func TestReadinessFlipsOneMarginBeforeAdmissionCloses(t *testing.T) {
	for _, tier := range []storagetier.Tier{storagetier.Standard, storagetier.SlowStorage} {
		t.Run(string(tier), func(t *testing.T) {
			timing := materialProofTimingFor(tier)
			clock := &materialTestClock{now: time.Unix(1000, 0)}
			var proofs atomic.Int32
			e := newMaterialEligibility(clock.Now, func(context.Context) (bool, error) {
				// The first proof succeeds; every renewal answers "not ready".
				return proofs.Add(1) == 1, nil
			}, materialReproofInterval)
			e.SetProofTiming(timing)
			if ready, err := e.Reprove(t.Context()); !ready || err != nil {
				t.Fatal(ready, err)
			}
			gate, _ := tierReadinessGate(t, e)
			const step = 100 * time.Millisecond
			var unready, closed time.Duration
			for age := time.Duration(0); age <= timing.Window()+step; age += step {
				if age > 0 && age%timing.Interval() == 0 && closed == 0 {
					_, _ = e.Reprove(t.Context())
				}
				ready, _, _ := e.Readiness()
				if !ready && unready == 0 {
					unready = age
					wantReadyz(t, gate, http.StatusServiceUnavailable, refusalProofHeadroom)
					wantAdmitted(t, gate, true)
				}
				if !e.Eligible() && closed == 0 {
					closed = age
				}
				clock.Advance(step)
			}
			if unready == 0 || closed == 0 {
				t.Fatalf("readiness dropped at %s, admission closed at %s", unready, closed)
			}
			if wantUnready := timing.Window() - timing.Margin() + step; unready > wantUnready || unready < wantUnready-step {
				t.Fatalf("readiness dropped at %s, want just past %s", unready, timing.Window()-timing.Margin())
			}
			if closed != timing.Window() || closed-unready < timing.Margin()-step {
				t.Fatalf("admission closed at %s, readiness dropped at %s; want the margin %s between them", closed, unready, timing.Margin())
			}
			// The expiry was latched above: the member now has no proof.
			wantReadyz(t, gate, http.StatusServiceUnavailable, refusalProofMissing)
			wantAdmitted(t, gate, false)
		})
	}
}
