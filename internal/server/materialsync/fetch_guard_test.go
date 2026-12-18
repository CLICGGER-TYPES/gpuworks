package materialsync

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

func TestFetchGuardSingleflightAndNegativeCache(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	g := &FetchGuard{
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		NegativeTTL: 5 * time.Second,
	}

	var calls atomic.Int32
	gate := make(chan struct{})
	notHeld := &memberdata.NotHeldError{Tried: 2}

	const concurrent = 6
	errs := make([]error, concurrent)
	var wg sync.WaitGroup
	for i := range concurrent {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = g.Do(t.Context(), "file:abc", func(ctx context.Context) error {
				calls.Add(1)
				<-gate
				return notHeld
			})
		}(i)
	}
	// Wait until the single flight starts.
	deadline := time.Now().Add(time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("concurrent calls ran fn %d times, want 1", calls.Load())
	}
	for i, err := range errs {
		if !errors.Is(err, memberdata.ErrNotHeld) {
			t.Fatalf("caller %d err = %v, want ErrNotHeld", i, err)
		}
	}

	// Within 5 s TTL, another call hits the negative cache without running fn.
	mu.Lock()
	now = now.Add(4 * time.Second)
	mu.Unlock()
	if err := g.Do(t.Context(), "file:abc", func(context.Context) error {
		calls.Add(1)
		return nil
	}); !errors.Is(err, memberdata.ErrNotHeld) {
		t.Fatalf("cached err = %v, want ErrNotHeld", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("negative cache missed: calls = %d, want 1", calls.Load())
	}

	// Past 5 s TTL, the fetch runs again and clears the cache on success.
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	if err := g.Do(t.Context(), "file:abc", func(context.Context) error {
		calls.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("after TTL err = %v, want nil", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("after TTL calls = %d, want 2", calls.Load())
	}
}

func TestFetchGuardPerHolderConcurrencyCap(t *testing.T) {
	g := &FetchGuard{}
	releases := make([]func(), 0, MaxConcurrentFetchesPerHolder)
	for range MaxConcurrentFetchesPerHolder {
		rel, err := g.AcquireHolder(t.Context(), 7)
		if err != nil {
			t.Fatalf("acquire slot: %v", err)
		}
		releases = append(releases, rel)
	}
	// 5th concurrent fetch to holder 7 blocks until context expires.
	shortCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := g.AcquireHolder(shortCtx, 7); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("5th acquire on holder 7 = %v, want DeadlineExceeded", err)
	}
	// Another holder (8) has its own independent 4 slots.
	relOther, err := g.AcquireHolder(t.Context(), 8)
	if err != nil {
		t.Fatalf("acquire on holder 8 = %v", err)
	}
	relOther()
	// Releasing one slot on holder 7 lets the next acquire succeed.
	releases[0]()
	relNext, err := g.AcquireHolder(t.Context(), 7)
	if err != nil {
		t.Fatalf("acquire after release = %v", err)
	}
	relNext()
	for _, rel := range releases[1:] {
		rel()
	}
}

func TestFetchGuardPrioritizesReadPathDigests(t *testing.T) {
	g := &FetchGuard{}
	items := []Item{
		{Class: memberdata.ClassBatchFile, Key: "aaaa000000000000000000000000000000000000000000000000000000000001", Path: "batch-files/1"},
		{Class: memberdata.ClassModelLogo, Key: "bbbb000000000000000000000000000000000000000000000000000000000002", Path: "model-logos/2.png"},
		{Class: memberdata.ClassBenchmarkInput, Key: "cccc000000000000111111111111111111111111111111111111111111111113", Path: "benchmark-artifacts/tokenizer-cccc000000000000.json"},
		{Class: memberdata.ClassCatalogPackage, Key: "dddd000000000000000000000000000000000000000000000000000000000004", Path: "catalog-packages/4"},
	}
	// Read path asked for the catalog package first, then the tokenizer by 16-hex prefix.
	g.Prioritize(items[3].Key)
	g.Prioritize("cccc000000000000")

	ordered, prioCount := g.OrderForCompletion(items, 1)
	if prioCount != 2 {
		t.Fatalf("prioCount = %d, want 2", prioCount)
	}
	if ordered[0].Key != items[3].Key || ordered[1].Key != items[2].Key {
		t.Fatalf("prioritized front = [%s, %s], want [%s, %s]", ordered[0].Key, ordered[1].Key, items[3].Key, items[2].Key)
	}
	// Remaining items follow resumeAt=1 order (items[1], items[0]).
	if ordered[2].Key != items[1].Key || ordered[3].Key != items[0].Key {
		t.Fatalf("rest = [%s, %s], want [%s, %s]", ordered[2].Key, ordered[3].Key, items[1].Key, items[0].Key)
	}

	g.Invalidate(items[3].Key)
	ordered, prioCount = g.OrderForCompletion(items, 0)
	if prioCount != 1 || ordered[0].Key != items[2].Key {
		t.Fatalf("after invalidate: prioCount=%d front=%s", prioCount, ordered[0].Key)
	}
}
