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

func TestFetchGuardCanceledLastWaiterEvictsFlightSoNextCallerStartsFresh(t *testing.T) {
	g := &FetchGuard{}
	flight1Started := make(chan struct{})
	releaseFlight1 := make(chan struct{})
	flight2Started := make(chan struct{})
	releaseFlight2 := make(chan struct{})

	ctx1, cancel1 := context.WithCancel(t.Context())
	err1Ch := make(chan error, 1)
	go func() {
		err1Ch <- g.Do(ctx1, "file:k", func(fctx context.Context) error {
			close(flight1Started)
			// Stay blocked even after fctx cancels to simulate a slow cleanup,
			// proving caller 2 never joins this zombie flight and flight 1's
			// late exit never removes flight 2 from g.inFlight.
			<-releaseFlight1
			return fctx.Err()
		})
	}()
	<-flight1Started
	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err)
	}

	// Caller 2 immediately starts a fresh flight while flight 1 is still winding down.
	var flight2Calls atomic.Int32
	err2Ch := make(chan error, 1)
	go func() {
		err2Ch <- g.Do(t.Context(), "file:k", func(fctx context.Context) error {
			flight2Calls.Add(1)
			close(flight2Started)
			<-releaseFlight2
			return nil
		})
	}()
	<-flight2Started

	// Now let zombie flight 1 finish while flight 2 is still running.
	close(releaseFlight1)
	// Caller 3 must coalesce onto flight 2, not start a third flight (proving
	// zombie flight 1 did not delete flight 2 from g.inFlight).
	err3Ch := make(chan error, 1)
	go func() {
		err3Ch <- g.Do(t.Context(), "file:k", func(fctx context.Context) error {
			flight2Calls.Add(1)
			return nil
		})
	}()
	// Wait briefly until caller 3 joins flight 2, then release flight 2.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		g.mu.Lock()
		call := g.inFlight["file:k"]
		waiters := 0
		if call != nil {
			waiters = call.waiters
		}
		g.mu.Unlock()
		if waiters == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseFlight2)
	if err2, err3 := <-err2Ch, <-err3Ch; err2 != nil || err3 != nil {
		t.Fatalf("caller 2/3 errors = %v, %v", err2, err3)
	}
	if flight2Calls.Load() != 1 {
		t.Fatalf("flight2Calls = %d, want 1 (caller 3 coalesced onto flight 2)", flight2Calls.Load())
	}
}

func TestFetchGuardNegativeCacheBoundedAndEvictsExpiredThenEarliest(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	g := &FetchGuard{
		Now:                func() time.Time { return now },
		NegativeTTL:        5 * time.Second,
		MaxNegativeEntries: 3,
	}
	miss := &memberdata.NotHeldError{Tried: 1}
	g.RecordFailure("file:k1", miss)
	now = now.Add(time.Second)
	g.RecordFailure("file:k2", miss)
	now = now.Add(time.Second)
	g.RecordFailure("file:k3", miss)

	// Adding k4 while all 3 are unexpired evicts earliest-expiring (k1).
	now = now.Add(time.Second)
	g.RecordFailure("file:k4", miss)
	if _, ok := g.CachedFailure("file:k1"); ok {
		t.Fatal("expected earliest-expiring k1 to be evicted")
	}
	if _, ok := g.CachedFailure("file:k4"); !ok {
		t.Fatal("expected k4 to be cached")
	}

	// Advance past k2's expiry: adding k5 prunes expired k2 without evicting k3/k4.
	now = now.Add(3 * time.Second)
	g.RecordFailure("file:k5", miss)
	if _, ok := g.CachedFailure("file:k3"); !ok {
		t.Fatal("expected unexpired k3 to remain after expired k2 was pruned")
	}
	if _, ok := g.CachedFailure("file:k4"); !ok {
		t.Fatal("expected unexpired k4 to remain")
	}
	if _, ok := g.CachedFailure("file:k5"); !ok {
		t.Fatal("expected k5 to be cached")
	}
}

func TestFetchGuardInvalidateClearsTokenizerFilenameKey(t *testing.T) {
	g := &FetchGuard{}
	digest := "abcdef0123456789000000000000000000000000000000000000000000000000"
	g.RecordFailure("tokenizer:tokenizer-abcdef0123456789.json", &memberdata.NotHeldError{Tried: 1})
	if _, ok := g.CachedFailure("tokenizer:tokenizer-abcdef0123456789.json"); !ok {
		t.Fatal("expected tokenizer failure to be cached")
	}
	g.Invalidate(digest)
	if _, ok := g.CachedFailure("tokenizer:tokenizer-abcdef0123456789.json"); ok {
		t.Fatal("expected Invalidate(digest) to clear tokenizer filename key")
	}
}

func TestFetchGuardDoFreshBypassesAndClearsNegativeCache(t *testing.T) {
	now := time.Unix(1700000000, 0)
	g := &FetchGuard{
		Now:         func() time.Time { return now },
		NegativeTTL: 5 * time.Second,
	}
	miss := &memberdata.NotHeldError{Tried: 1}
	var calls int
	// A failing DoFresh must not populate the negative cache and a subsequent
	// DoFresh within NegativeTTL must still execute fresh.
	if err := g.DoFresh(context.Background(), "file:abc", func(context.Context) error {
		calls++
		return miss
	}); !errors.Is(err, miss) {
		t.Fatalf("first DoFresh = %v, want %v", err, miss)
	}
	if _, hit := g.CachedFailure("file:abc"); hit {
		t.Fatal("DoFresh failure unexpectedly populated read-path negative cache")
	}
	if err := g.DoFresh(context.Background(), "file:abc", func(context.Context) error {
		calls++
		return miss
	}); !errors.Is(err, miss) {
		t.Fatalf("second DoFresh = %v, want %v", err, miss)
	}
	if calls != 2 {
		t.Fatalf("DoFresh calls = %d, want 2", calls)
	}

	// Even when a read-path failure is cached, DoFresh still probes fresh and
	// clears the negative cache once the fetch succeeds.
	g.RecordFailure("file:abc", miss)
	if err := g.DoFresh(context.Background(), "file:abc", func(context.Context) error {
		calls++
		return nil
	}); err != nil {
		t.Fatalf("DoFresh recovery = %v", err)
	}
	if calls != 3 {
		t.Fatalf("DoFresh calls after recovery = %d, want 3", calls)
	}
	if _, hit := g.CachedFailure("file:abc"); hit {
		t.Fatal("successful DoFresh did not clear read-path negative cache")
	}
}
