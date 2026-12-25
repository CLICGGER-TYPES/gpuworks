package cluster

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// GWKS-905: Database.Leader / Database.Members / Database.Transfer must not
// hang business-generation shutdown on a blocked go-dqlite client.FindLeader
// backoff or unpatched attempt timeout once a requested stop has begun.
func TestBoundLeaderClientCallAbandonsBlockedSearchOnStop(t *testing.T) {
	t.Run("caller cancel after stop begins abandons immediately without marking leaderless", func(t *testing.T) {
		stop := &StopDeadline{grace: time.Minute, retry: time.Minute}
		stop.Begin(time.Now().Add(time.Minute), time.Now().Add(2*time.Minute))

		entered := make(chan struct{})
		release := make(chan struct{})
		defer close(release)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := boundLeaderClientCall(ctx, stop, make(chan struct{}, 2), func(context.Context) (uint64, error) {
				close(entered)
				// Ignore context cancellation as go-dqlite's FindLeader backoff does.
				<-release
				return 0, errors.New("late failure")
			})
			done <- err
		}()

		<-entered
		cancel()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("boundLeaderClientCall blocked on ignored cancellation after stop began")
		}
		if stop.isLeaderless() {
			t.Fatal("caller cancellation falsely marked the cluster leaderless")
		}
	})

	t.Run("stop beginning while blocked after caller cancel abandons immediately", func(t *testing.T) {
		stop := &StopDeadline{grace: time.Minute, retry: time.Minute}
		entered := make(chan struct{})
		release := make(chan struct{})
		defer close(release)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := boundLeaderClientCall(ctx, stop, make(chan struct{}, 2), func(context.Context) (uint64, error) {
				close(entered)
				<-release
				return 0, errors.New("late failure")
			})
			done <- err
		}()

		<-entered
		cancel()
		// Outside a stop, caller cancel waits for fn to finish.
		select {
		case err := <-done:
			t.Fatalf("returned early before stop began: %v", err)
		case <-time.After(40 * time.Millisecond):
		}

		// Once stop begins, the blocked call is abandoned immediately.
		stop.Begin(time.Now().Add(time.Minute), time.Now().Add(2*time.Minute))
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("boundLeaderClientCall did not abandon after StopDeadline.Begin")
		}
		if stop.isLeaderless() {
			t.Fatal("caller cancellation falsely marked the cluster leaderless")
		}
	})

	t.Run("stop deadline cuts a live search with ErrStopNotSent and skips subsequent calls past end", func(t *testing.T) {
		stop := &StopDeadline{grace: 50 * time.Millisecond, retry: 50 * time.Millisecond}
		now := time.Now()
		stop.Begin(now.Add(50*time.Millisecond), now.Add(100*time.Millisecond))

		release := make(chan struct{})
		defer close(release)

		var calls atomic.Int32
		_, err := boundLeaderClientCall(t.Context(), stop, make(chan struct{}, 2), func(context.Context) (uint64, error) {
			calls.Add(1)
			<-release
			return 0, errors.New("stuck")
		})
		if !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("cut search err = %v, want ErrStopNotSent", err)
		}
		if !stop.isLeaderless() {
			t.Fatal("cut search did not mark stop leaderless")
		}

		// Wait until stop.end has passed, then verify a new call fails at once
		// without invoking fn.
		time.Sleep(120 * time.Millisecond)
		before := calls.Load()
		_, err = boundLeaderClientCall(t.Context(), stop, make(chan struct{}, 2), func(context.Context) (uint64, error) {
			calls.Add(1)
			return 1, nil
		})
		if !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("post-end err = %v, want ErrStopNotSent", err)
		}
		if calls.Load() != before {
			t.Fatalf("fn was invoked %d times past stop end, want 0", calls.Load()-before)
		}
	})

	t.Run("successful call outside or before cut returns value and records leader", func(t *testing.T) {
		stop := &StopDeadline{grace: time.Minute, retry: time.Minute}
		stop.leaderless.Store(true)
		stop.Begin(time.Now().Add(time.Minute), time.Now().Add(2*time.Minute))

		got, err := boundLeaderClientCall(t.Context(), stop, make(chan struct{}, 2), func(context.Context) (uint64, error) {
			return 42, nil
		})
		if err != nil || got != 42 {
			t.Fatalf("got (%d, %v), want (42, nil)", got, err)
		}
		if stop.isLeaderless() {
			t.Fatal("successful leader call did not clear leaderless mark before stop end")
		}
	})
}
