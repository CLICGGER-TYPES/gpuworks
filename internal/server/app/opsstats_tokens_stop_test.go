package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The final token write of a stop (ADR 0112 decision 9): once the stop gave
// one up as not sent, the stop's later final flushes do not make it again.
//
//	CGO_ENABLED=0 go test -run 'TestFinalTokenWrite' ./internal/server/app/

// stopNotSent is the failure of a token write a stopping member gave up
// while it waited for a database leader, as the store repo returns it.
func stopNotSent() error {
	client := errors.New("no available dqlite leader server found")
	pool := fmt.Errorf("%w: %w", cluster.ErrStopNotSent, client)
	return errors.Join(opsstats.ErrTokenWriteRolledBack, opsstats.ErrStopWriteNotSent, fmt.Errorf("%w: %w", store.ErrStopWriteNotSent, pool))
}

// countTokenWrites puts fail in front of the writer's store write: each
// write is counted, and one fail refuses is not made.
func countTokenWrites(ops *opsstats.Service, fail func(n int, f opsstats.TokenFlush) error) *atomic.Int32 {
	var calls atomic.Int32
	write, _ := ops.TokenWriters()
	ops.SetTokenWriters(func(ctx context.Context, f opsstats.TokenFlush) (opsstats.TokenFlushResult, error) {
		if err := fail(int(calls.Add(1)), f); err != nil {
			return opsstats.TokenFlushResult{}, err
		}
		return write(ctx, f)
	}, nil)
	return &calls
}

// A stop runs its final flush three times (the statistics loop's end, the
// request sinks' flush, the close). The first one's token write is given up
// as not sent; the other two do not make it again, and nothing is taken as
// written.
func TestFinalTokenWriteGivenUpByTheStopIsNotMadeAgain(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	ops.StartTokenWrites(context.Background(), func() int64 { return 0 })
	calls := countTokenWrites(ops, func(int, opsstats.TokenFlush) error { return stopNotSent() })
	ops.ObserveRequest(finished(17, 3, now, 100, 0))
	ops.FinalFlush()
	ops.FinalFlush()
	ops.FinalFlush()
	if got := calls.Load(); got != 1 {
		t.Fatalf("the stop made its final token write %d times, want once", got)
	}
	if n := tokenRequests(t, st); n != 0 {
		t.Fatalf("%d requests written, want none: the write was not sent", n)
	}
	if writers, _ := st.MeteringWriters(context.Background()); len(writers) != 1 || writers[0].FlushedThroughMS == store.MeteringWriterDone {
		t.Fatalf("writers = %+v, want this one not marked done", writers)
	}
	if ops.Passes().FlushErr == "" {
		t.Fatal("the status no longer names the write the stop gave up")
	}
}

// The three callers may overlap: the writer's lock orders them, so the ones
// that come after the write was given up still do not make it.
func TestFinalTokenWriteGivenUpByTheStopIsNotMadeAgainByConcurrentFlushes(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
	ops, _, _ := newTestOpsStats(t, &now)
	calls := countTokenWrites(ops, func(int, opsstats.TokenFlush) error {
		time.Sleep(20 * time.Millisecond)
		return stopNotSent()
	})
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ops.FlushUsage(context.Background(), true)
		}()
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("three overlapping final flushes made the token write %d times, want once", got)
	}
}

// A final write that succeeds changes nothing: each later final flush
// writes again, and carries what the gateway finished in between.
func TestFinalTokenWriteThatSucceedsIsStillMadeByEachFlush(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	calls := countTokenWrites(ops, func(int, opsstats.TokenFlush) error { return nil })
	ops.ObserveRequest(finished(17, 3, now, 100, 0))
	ops.FinalFlush()
	ops.ObserveRequest(finished(17, 3, now, 100, 0))
	ops.FinalFlush()
	ops.FinalFlush()
	if got := calls.Load(); got != 3 {
		t.Fatalf("final token writes = %d, want 3", got)
	}
	if n := tokenRequests(t, st); n != 2 {
		t.Fatalf("%d requests written, want both", n)
	}
	if writers, _ := st.MeteringWriters(context.Background()); len(writers) != 1 || writers[0].FlushedThroughMS != store.MeteringWriterDone {
		t.Fatalf("writers = %+v, want this one done", writers)
	}
}

// Any other failure of a final write keeps the next final flush trying: a
// write that rolled back for another reason, and one whose outcome the stop
// does not know (which stays pending and is resolved by the next write).
func TestFinalTokenWriteThatFailsOtherwiseIsTriedAgain(t *testing.T) {
	for name, failure := range map[string]error{
		"rolled back":     fmt.Errorf("%w: %w", opsstats.ErrTokenWriteRolledBack, errors.New("database is locked")),
		"outcome unknown": fmt.Errorf("%w: %w", store.ErrStopWriteOutcomeUnknown, context.DeadlineExceeded),
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
			ops, st, _ := newTestOpsStats(t, &now)
			calls := countTokenWrites(ops, func(n int, _ opsstats.TokenFlush) error {
				if n < 3 {
					return failure
				}
				return nil
			})
			ops.ObserveRequest(finished(17, 3, now, 100, 0))
			ops.FinalFlush()
			ops.FinalFlush()
			ops.FinalFlush()
			if got := calls.Load(); got != 3 {
				t.Fatalf("final token writes = %d, want 3", got)
			}
			if n := tokenRequests(t, st); n != 1 {
				t.Fatalf("%d requests written, want the one request once", n)
			}
			if writers, _ := st.MeteringWriters(context.Background()); len(writers) != 1 || writers[0].FlushedThroughMS != store.MeteringWriterDone {
				t.Fatalf("writers = %+v, want this one done", writers)
			}
		})
	}
}

// Only a final write counts: a minute's write the stop gave up as not sent
// leaves the final write to be made.
func TestFinalTokenWriteIsMadeAfterAMinuteWriteTheStopGaveUp(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	calls := countTokenWrites(ops, func(_ int, f opsstats.TokenFlush) error {
		if !f.Final {
			return stopNotSent()
		}
		return nil
	})
	ops.ObserveRequest(finished(17, 3, now, 100, 0))
	if err := ops.FlushUsage(context.Background(), false); !errors.Is(err, store.ErrStopWriteNotSent) {
		t.Fatalf("minute write: %v, want the stop's refusal", err)
	}
	ops.FinalFlush()
	if got := calls.Load(); got != 2 {
		t.Fatalf("token writes = %d, want the minute's and the final one", got)
	}
	if n := tokenRequests(t, st); n != 1 {
		t.Fatalf("%d requests written, want 1", n)
	}
}
