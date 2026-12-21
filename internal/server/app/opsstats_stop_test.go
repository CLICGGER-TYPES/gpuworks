package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/opsstats"
)

// Once stop begins (ctx is canceled), opsStats.run does not start a card-time
// snapshot read even when gpuTick.C is ready at the same instant, and goes
// straight to finalFlush (GWKS-1203).
func TestOpsStatsRunDoesNotSampleGPUTimeAfterStop(t *testing.T) {
	now := time.Date(2026, 12, 16, 11, 30, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	ops.SetGPUSampleInterval(time.Millisecond)

	var canceledReads atomic.Int32
	ops.SetSnapshotGPUTime(func(ctx context.Context) (opsstats.GPUTimeSnapshot, error) {
		if ctx.Err() != nil {
			canceledReads.Add(1)
		}
		return st.OpsStatsRepo().GPUTimeSnapshot(ctx)
	})

	// Already canceled before run starts: zero reads, finalFlush still runs.
	ops.ObserveRequest(finished(17, 3, now, 100, 0))
	preCanceled, cancelPre := context.WithCancel(t.Context())
	cancelPre()
	ops.Run(preCanceled)
	if got := canceledReads.Load(); got != 0 {
		t.Fatalf("pre-canceled run performed %d card-time reads", got)
	}
	if n := tokenRequests(t, st); n != 1 {
		t.Fatalf("finalFlush wrote %d requests, want 1", n)
	}

	// Repeated concurrent races between a 1 ms gpuTick and stop: never start
	// a snapshot read after ctx is canceled.
	for range 40 {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			ops.Run(ctx)
		}()
		time.Sleep(time.Millisecond)
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("opsStats.run did not stop promptly")
		}
	}
	if got := canceledReads.Load(); got != 0 {
		t.Fatalf("opsStats.run performed %d card-time reads with a canceled ctx", got)
	}
}

// An in-flight card-time snapshot read receives the loop's ctx, so stop
// cancels the read instead of delaying finalFlush for an unbounded read.
func TestOpsStatsRunCancelsInFlightGPUTimeSnapshotOnStop(t *testing.T) {
	now := time.Date(2026, 12, 16, 11, 35, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	ops.SetGPUSampleInterval(time.Millisecond)

	entered := make(chan struct{})
	var sawCancel atomic.Bool
	ops.SetSnapshotGPUTime(func(ctx context.Context) (opsstats.GPUTimeSnapshot, error) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-ctx.Done()
		sawCancel.Store(true)
		return opsstats.GPUTimeSnapshot{}, ctx.Err()
	})

	ops.ObserveRequest(finished(17, 3, now, 250, 0))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ops.Run(ctx)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("card-time snapshot was not called")
	}

	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("opsStats.run delayed finalFlush after ctx cancellation")
	}
	if !sawCancel.Load() {
		t.Fatal("in-flight GPUTimeSnapshot did not observe ctx cancellation")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stop took %s, want prompt return to finalFlush", elapsed)
	}
	if n := tokenRequests(t, st); n != 1 {
		t.Fatalf("finalFlush wrote %d requests, want 1", n)
	}
}

// sampleGPUTime refuses to read once ctx is already canceled.
func TestSampleGPUTimeRefusesCanceledContext(t *testing.T) {
	now := time.Date(2026, 12, 16, 11, 40, 0, 0, time.UTC)
	ops, _, _ := newTestOpsStats(t, &now)
	var called atomic.Bool
	ops.SetSnapshotGPUTime(func(ctx context.Context) (opsstats.GPUTimeSnapshot, error) {
		called.Store(true)
		return opsstats.GPUTimeSnapshot{}, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ops.SampleGPUTime(ctx, now, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("sampleGPUTime = %v, want context.Canceled", err)
	}
	if called.Load() {
		t.Fatal("sampleGPUTime read the store with a canceled ctx")
	}
}
