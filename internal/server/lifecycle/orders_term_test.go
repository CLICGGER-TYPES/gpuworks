package lifecycle

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// Single-node servers never call RequireTerm: LockForTerm acquires the order
// lock immediately without waiting for BeginTerm.
func TestOrdersLockForTermImmediateWithoutRequireTerm(t *testing.T) {
	var o Orders
	unlock, err := o.LockForTerm(context.Background())
	if err != nil {
		t.Fatalf("LockForTerm without RequireTerm: %v", err)
	}
	unlock()
}

// On a cluster member (RequireTerm), LockForTerm blocks until BeginTerm resets
// wake sightings and opens the gate, blocks again after EndTerm, and returns
// ErrTermNotReady when ctx expires first.
func TestOrdersLockForTermWaitsForBeginTermAndClearsSightings(t *testing.T) {
	var o Orders
	o.RequireTerm()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	o.Sightings().Ordered(7, "inst-x", now.Add(-2*time.Hour))

	// Before BeginTerm, a short context times out with ErrTermNotReady.
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := o.LockForTerm(shortCtx); !errors.Is(err, ErrTermNotReady) {
		t.Fatalf("before BeginTerm: err = %v, want ErrTermNotReady", err)
	}

	// Waiting caller unblocks as soon as BeginTerm runs, and sees cleared sightings.
	acquired := make(chan bool, 1)
	go func() {
		unlock, err := o.LockForTerm(context.Background())
		if err != nil {
			acquired <- false
			return
		}
		held := o.Sightings().Holds(7)
		unlock()
		acquired <- !held
	}()
	time.Sleep(20 * time.Millisecond)
	o.BeginTerm()
	if ok := <-acquired; !ok {
		t.Fatal("LockForTerm either failed or observed stale pre-term sightings after BeginTerm")
	}

	// EndTerm closes the gate and clears sightings written during the term.
	o.Sightings().Ordered(7, "inst-y", now)
	o.EndTerm()
	if o.Sightings().Holds(7) {
		t.Fatal("EndTerm left wake sightings behind")
	}
	shortCtx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if _, err := o.LockForTerm(shortCtx2); !errors.Is(err, ErrTermNotReady) {
		t.Fatalf("after EndTerm: err = %v, want ErrTermNotReady", err)
	}

	// Concurrent BeginTerm/EndTerm/LockForTerm stays race-free.
	var wg sync.WaitGroup
	ctx, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stop()
	wg.Add(2)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			o.BeginTerm()
			time.Sleep(5 * time.Millisecond)
			o.EndTerm()
			time.Sleep(5 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			reqCtx, c := context.WithTimeout(ctx, 20*time.Millisecond)
			unlock, err := o.LockForTerm(reqCtx)
			c()
			if err == nil {
				unlock()
			}
		}
	}()
	wg.Wait()
}

// Repeated BeginTerm must not double-close termReadyCh (still resetting
// sightings), and repeated EndTerm while inactive must not replace termReadyCh
// and orphan callers already blocked in LockForTerm.
func TestOrdersRepeatedBeginTermAndEndTermAreSafe(t *testing.T) {
	var o Orders
	o.RequireTerm()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	// Start a waiter while inactive, then call EndTerm again: the waiter must
	// still wake when BeginTerm runs.
	woke := make(chan error, 1)
	go func() {
		unlock, err := o.LockForTerm(context.Background())
		if err == nil {
			unlock()
		}
		woke <- err
	}()
	time.Sleep(20 * time.Millisecond)
	o.EndTerm()
	o.EndTerm()

	o.Sightings().Ordered(9, "inst-a", now)
	o.BeginTerm()
	select {
	case err := <-woke:
		if err != nil {
			t.Fatalf("waiter failed after repeated EndTerm + BeginTerm: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter was orphaned by repeated EndTerm")
	}

	// Second BeginTerm while active must not panic and still clears sightings.
	o.Sightings().Ordered(9, "inst-b", now)
	o.BeginTerm()
	if o.Sightings().Holds(9) {
		t.Fatal("second BeginTerm did not reset wake sightings")
	}
}
