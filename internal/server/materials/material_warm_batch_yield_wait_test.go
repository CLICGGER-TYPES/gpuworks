//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

func warmYieldActiveProof(t *testing.T) (*Eligibility, chan struct{}, <-chan error) {
	return warmYieldProofResult(t, true, nil)
}

func warmYieldProofResult(t *testing.T, result bool, failure error) (*Eligibility, chan struct{}, <-chan error) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	e := NewEligibility(time.Now, func(ctx context.Context) (bool, error) {
		if calls.Add(1) == 1 {
			return true, nil
		}
		close(entered)
		select {
		case <-release:
			return result, failure
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}, ReproofInterval)
	if ready, err := e.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("initial scheduling result ready=%v err=%v", ready, err)
	}
	done := make(chan error, 1)
	go func() { _, err := e.Reprove(t.Context()); done <- err }()
	<-entered
	t.Cleanup(e.Stop)
	return e, release, done
}

// These cases test only how a warm group's yield waits on the eligibility
// proof: whom it waits for, when it stops and how long. They need no batch.
func TestMaterialWarmBatchYieldStopsAtCapturedProof(t *testing.T) {
	for _, mode := range []string{"caller-cancel", "invalidate", "stop", "proof-failure"} {
		t.Run(mode, func(t *testing.T) {
			var e *Eligibility
			var release chan struct{}
			var proofDone <-chan error
			if mode == "proof-failure" {
				e, release, proofDone = warmYieldProofResult(t, false, errors.New("real controlled proof failure"))
			} else {
				e, release, proofDone = warmYieldActiveProof(t)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- e.waitForActiveProof(ctx, 5*time.Second) }()
			select {
			case err := <-done:
				t.Fatalf("active proof skipped: %v", err)
			case <-time.After(15 * time.Millisecond):
			}
			switch mode {
			case "caller-cancel":
				cancel()
			case "invalidate":
				e.Invalidate(materialmodel.CloseMaterialPass)
			case "stop":
				e.Stop()
			case "proof-failure":
				close(release)
				if err := <-proofDone; err == nil {
					t.Fatal("failed proof unexpectedly succeeded")
				}

			}
			select {
			case err := <-done:
				if mode == "caller-cancel" {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("caller cancellation lost: %v", err)
					}
				} else if err != nil {
					t.Fatalf("proof cancellation became sender error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("captured proof completion did not release sender")
			}
			if mode != "proof-failure" {
				e.Stop()
				<-proofDone
			}
		})
	}
}

func TestMaterialWarmBatchYieldBypassesUnprovenOrInactiveProof(t *testing.T) {
	for _, mode := range []string{"nil", "cold", "expired", "stopped", "no-proof", "proof-canceled", "run-canceled", "exact-headroom"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			proof, cancelProof := context.WithCancel(t.Context())
			defer cancelProof()
			e := NewEligibility(func() time.Time { return now }, nil, ReproofInterval)
			<-e.proofSlot
			slot := e.proofSlot
			defer func() { slot <- struct{}{} }()
			e.deadline = now.Add(10 * time.Second)
			e.proofCtx = proof
			switch mode {
			case "nil":
				e = nil
			case "cold":
				e.deadline = time.Time{}
			case "expired":
				e.deadline = now
			case "stopped":
				e.stopped = true
			case "no-proof":
				e.proofCtx = nil
			case "proof-canceled":
				cancelProof()
			case "run-canceled":
				c, stop := context.WithCancel(t.Context())
				stop()
				e.runCtx = c
			case "exact-headroom":
				e.deadline = now.Add(5 * time.Second)
			}
			done := make(chan error, 1)
			go func() { done <- e.waitForActiveProof(t.Context(), 5*time.Second) }()
			if mode == "exact-headroom" {
				select {
				case err := <-done:
					t.Fatalf("exact threshold skipped proof: %v", err)
				case <-time.After(15 * time.Millisecond):
				}
				cancelProof()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("bypass blocked")
			}
		})
	}
}

// A snapshot barrier ensures the caller actually enters waitForActiveProof.
// These cases test scheduling only; native cases use real membership grants.
func warmYieldSnapshot(t *testing.T) (*Eligibility, context.CancelFunc, <-chan struct{}, chan struct{}) {
	t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	var observed atomic.Bool
	now := time.Now()
	e := NewEligibility(func() time.Time {
		if observed.CompareAndSwap(false, true) {
			close(entered)
			<-resume
		}
		return now
	}, nil, ReproofInterval)
	proof, cancel := context.WithCancel(t.Context())
	e.deadline = now.Add(10 * time.Second)
	e.proofCtx = proof
	<-e.proofSlot
	return e, cancel, entered, resume
}

func TestMaterialWarmBatchYieldDoesNotChaseReplacement(t *testing.T) {
	e, finishOld, entered, resume := warmYieldSnapshot(t)
	defer finishOld()
	done := make(chan error, 1)
	go func() { done <- e.waitForActiveProof(t.Context(), 5*time.Second) }()
	<-entered
	close(resume)
	replacement, stop := context.WithCancel(t.Context())
	defer stop()
	e.mu.Lock()
	e.proofCtx = replacement
	e.mu.Unlock()
	finishOld()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("sender chased the replacement proof")
	}
	// Replacement still owns the token and is live throughout the assertion.
	if replacement.Err() != nil || len(e.proofSlot) != 0 {
		t.Fatal("replacement was not held")
	}
	e.proofSlot <- struct{}{}
}

func TestMaterialWarmBatchYieldReturnsSlotBeforeFreshCheck(t *testing.T) {
	e, finishOld, entered, resume := warmYieldSnapshot(t)
	defer finishOld()
	done := make(chan error, 1)
	go func() { done <- e.waitForActiveProof(t.Context(), 5*time.Second) }()
	<-entered
	close(resume)
	// Synchronize past the snapshot. The old proof stays live, so only receipt
	// of this newly supplied token can end the wait.
	e.mu.Lock()
	old := e.proofCtx
	e.mu.Unlock()
	e.proofSlot <- struct{}{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("available slot did not release sender")
	}
	if old.Err() != nil {
		t.Fatal("old proof cancellation hid token path")
	}
	select {
	case <-e.proofSlot:
		e.proofSlot <- struct{}{}
	case <-time.After(time.Second):
		t.Fatal("warm waiter retained proof slot")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := e.waitForActiveProof(ctx, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("already canceled sender lost error: %v", err)
	}
}

func TestMaterialWarmBatchYieldBoundsSlowProofAndShortHeadroom(t *testing.T) {
	for _, mode := range []string{"existing-cadence", "short-valid-deadline", "operation-cap"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			proof, finish := context.WithCancel(t.Context())
			defer finish()
			e := NewEligibility(time.Now, nil, ReproofInterval)
			e.deadline = now.Add(10 * time.Second)
			e.proofCtx = proof
			<-e.proofSlot
			defer func() { e.proofSlot <- struct{}{} }()
			cap := 5 * time.Second
			expected := ReproofInterval
			switch mode {
			case "short-valid-deadline":
				e.deadline = now.Add(150 * time.Millisecond)
				expected = 150 * time.Millisecond
			case "operation-cap":
				cap = 150 * time.Millisecond
				expected = cap
			}
			ctx, cancel := context.WithTimeout(t.Context(), expected+750*time.Millisecond)
			defer cancel()
			deadline, epoch := e.deadline, e.epoch
			started := time.Now()
			err := e.waitForActiveProof(ctx, cap)
			elapsed := time.Since(started)
			if err != nil {
				t.Fatalf("schedule wait did not finish within existing bound: elapsed=%v err=%v", elapsed, err)
			}
			if elapsed < expected-50*time.Millisecond {
				t.Fatalf("valid active proof bypassed bounded warm wait: elapsed=%v expected=%v", elapsed, expected)
			}
			if proof.Err() != nil || len(e.proofSlot) != 0 {
				t.Fatal("elapsed scheduling bound canceled proof or changed slot ownership")
			}
			if ctx.Err() != nil {
				t.Fatal("scheduling bound consumed caller deadline")
			}
			if e.deadline != deadline || e.epoch != epoch {
				t.Fatal("scheduling wait changed proof authority")
			}
		})
	}
}
