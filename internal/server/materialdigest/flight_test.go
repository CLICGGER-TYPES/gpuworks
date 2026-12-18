package materialdigest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// While one key is being read, another key answers without waiting; two
// concurrent uses of the same key read once.
func TestLockScopeAndSingleFlight(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	bigData := make([]byte, 1<<20)
	big := ffs.put("big", bigData, written)
	big.release = make(chan struct{})
	small := []byte("small")
	ffs.put("small", small, written)
	admit(t, c, "big", "small")
	digestOK(t, c, "small", small)

	var wg sync.WaitGroup
	results := make([]Result, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = c.Digest(context.Background(), "big", int64(len(bigData)))
		}()
	}
	<-big.started
	done := make(chan struct{})
	go func() {
		defer close(done)
		digestOK(t, c, "small", small)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a use of another key waited for the read in progress")
	}
	close(big.release)
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil || results[i].Digest != sum(bigData) {
			t.Fatalf("use %d: %+v %v", i, results[i], errs[i])
		}
	}
	if n := big.readCount(); n != 1 {
		t.Fatalf("content reads of the same key = %d, want 1", n)
	}
}

// A read slower than every requester's deadline: each probe gives up at its
// wait with no verdict, the read goes on in the cache's context, and once it
// is done a probe answers from the table without reading. A mutant that
// reads in the first requester's context never gets there.
func TestRepeatedTimeoutsEndInACachedDigest(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	data := make([]byte, 1<<10)
	file := ffs.put("k", data, written)
	file.release = make(chan struct{})
	admit(t, c, "k")
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := c.Probe(ctx, "k", int64(len(data)), 10*time.Millisecond)
		cancel()
		if !errors.Is(err, ErrPending) {
			t.Fatalf("probe %d: %v, want ErrPending", i, err)
		}
	}
	// The proof's own context ends too (it was invalidated): only its wait.
	ctx, cancel := context.WithCancel(context.Background())
	proof := make(chan error, 1)
	go func() { _, err := c.Digest(ctx, "k", int64(len(data))); proof <- err }()
	waitForFlightWaiter(t, c, 6)
	cancel()
	if err := <-proof; !errors.Is(err, context.Canceled) {
		t.Fatalf("proof: %v", err)
	}
	close(file.release)
	deadline := time.Now().Add(5 * time.Second)
	for c.Stats().Entries == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	got, err := c.Probe(context.Background(), "k", int64(len(data)), 10*time.Millisecond)
	if err != nil || got.ReadBytes != 0 || got.Digest != sum(data) {
		t.Fatalf("probe after the read: %+v %v", got, err)
	}
	if n := file.readCount(); n != 1 {
		t.Fatalf("content reads = %d, want 1", n)
	}
}

// A waiter whose own context ends stops alone; the read goes on and is
// recorded.
func TestWaiterStopsOnItsOwnContext(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	data := make([]byte, 1<<10)
	file := ffs.put("k", data, written)
	file.release = make(chan struct{})
	admit(t, c, "k")
	other := make(chan error, 1)
	go func() { _, err := c.Digest(context.Background(), "k", int64(len(data))); other <- err }()
	<-file.started
	ctx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() { _, err := c.Digest(ctx, "k", int64(len(data))); waiter <- err }()
	waitForFlightWaiter(t, c, 4)
	cancel()
	if err := <-waiter; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter err = %v", err)
	}
	close(file.release)
	if err := <-other; err != nil {
		t.Fatalf("the other requester stopped with the waiter: %v", err)
	}
	if c.Stats().Entries != 1 {
		t.Fatal("the digest was not recorded")
	}
}

// The refresher holds at most one slot: its round over several keys that
// have no entry (the prefetch) reads them one after another, so while it
// reads one slow file a requester's read of another file starts at once,
// and no more than Slots files are read together. A refresher that does
// not wait for each read would start them all and take both slots.
func TestRefresherHoldsAtMostOneSlot(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	q := []byte("q")
	ffs.put("q", q, written)
	admit(t, c, "r1", "r2", "r3", "r4", "q")
	digestOK(t, c, "q", q) // q has a fresh entry: the round leaves it
	var prefetch []*fakeFile
	for _, rel := range []string{"r1", "r2", "r3", "r4"} {
		f := ffs.put(rel, []byte(rel), written)
		f.release = make(chan struct{})
		prefetch = append(prefetch, f)
	}
	startedOf := func(files []*fakeFile) int {
		n := 0
		for _, f := range files {
			select {
			case <-f.started:
				n++
			default:
			}
		}
		return n
	}
	round := make(chan struct{})
	go func() { defer close(round); c.refreshOnce() }()
	deadline := time.Now().Add(5 * time.Second)
	for startedOf(prefetch) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := startedOf(prefetch); n != 1 {
		t.Fatalf("%d prefetch reads under way together, want the refresher's one", n)
	}

	// A requester's read of a changed file starts beside it.
	clock.Advance(time.Second)
	changed := ffs.put("q", []byte("Q"), clock.Now().Add(-time.Minute))
	changed.release = make(chan struct{})
	result := make(chan error, 1)
	go func() { _, err := c.Digest(context.Background(), "q", 1); result <- err }()
	select {
	case <-changed.started:
	case <-time.After(5 * time.Second):
		t.Fatal("a requester's read waited behind the refresher's")
	}
	time.Sleep(50 * time.Millisecond)
	if n := startedOf(prefetch); n != 1 {
		t.Fatalf("%d prefetch reads beside the requester's, want 1 (Slots %d)", n, Slots)
	}
	close(changed.release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	for _, f := range prefetch {
		close(f.release)
	}
	<-round
	for i, f := range prefetch {
		if f.readCount() != 1 {
			t.Fatalf("prefetch file %d read %d times", i, f.readCount())
		}
	}
}

// Closing the cache cancels a read under way and its waiters answer no
// verdict; the refresher returns.
func TestCloseCancelsTheReadUnderWay(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	data := make([]byte, 1<<10)
	file := ffs.put("k", data, written)
	file.release = make(chan struct{})
	admit(t, c, "k")
	c.Start(nil)
	got := make(chan error, 1)
	go func() { _, err := c.Digest(context.Background(), "k", int64(len(data))); got <- err }()
	<-file.started
	c.Close()
	close(file.release)
	if err := <-got; !errors.Is(err, ErrClosed) {
		t.Fatalf("waiter: %v, want ErrClosed", err)
	}
	select {
	case <-c.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresher did not return")
	}
	if c.Stats().Entries != 0 {
		t.Fatal("a canceled read was recorded")
	}
}

// waitForFlightWaiter gives a goroutine time to reach the flight; the cache
// has no hook for it, so it polls the open count until opens.
func waitForFlightWaiter(t *testing.T, c *Cache, opens int) {
	t.Helper()
	ffs, ok := c.opener.(*fakeFS)
	if !ok {
		ffs = c.opener.(*hookOpener).inner
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ffs.mu.Lock()
		n := ffs.opens
		ffs.mu.Unlock()
		if n >= opens {
			time.Sleep(20 * time.Millisecond)
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the waiter never opened the file")
}

// A requester that joins a computation already past its re-walk, after the
// path was renamed over, saw the new file: it gets no verdict, never the
// old file's digest. (Found by review: the flight carried no fingerprint.)
func TestJoinerThatSawAnotherFileGetsNoVerdict(t *testing.T) {
	written := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: written.Add(time.Minute)}
	ffs := newFakeFS()
	oldData, newData := []byte("old bytes!"), []byte("NEW bytes!")
	ffs.put("k", oldData, written)
	// Opens of k: the first requester's stat (1), the read (2), its
	// re-walk (3); the joiner's stat comes after the hook.
	op := &hookOpener{inner: ffs, rel: "k", n: 3}
	c, err := newCache("/data", Options{Window: testW, Renewal: testR, Now: clock.Now, Jitter: func(d time.Duration) time.Duration { return d / 2 }}, op)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	admit(t, c, "k")
	type answer struct {
		r   Result
		err error
	}
	joined := make(chan answer, 1)
	hooked := make(chan struct{})
	op.hook = func() {
		close(hooked)
		ffs.put("k", newData, written)
		go func() {
			r, err := c.Digest(context.Background(), "k", int64(len(newData)))
			joined <- answer{r, err}
		}()
		// Let the joiner reach the flight before the computation ends.
		waitForFlightWaiter(t, c, 5)
	}
	first, err := c.Digest(context.Background(), "k", int64(len(oldData)))
	if err != nil || first.Digest != sum(oldData) {
		t.Fatalf("the first requester: %+v %v, want the old file's digest", first, err)
	}
	select {
	case <-hooked:
	default:
		t.Fatal("the third open of k never happened: the read no longer re-walks the path")
	}
	var got answer
	select {
	case got = <-joined:
	case <-time.After(10 * time.Second):
		t.Fatal("the joiner never got an answer")
	}
	if got.r.Digest == sum(oldData) || !errors.Is(got.err, ErrChanged) {
		t.Fatalf("the joiner that saw the new file: %+v %v, want ErrChanged", got.r, got.err)
	}
	// The next use reads the new file.
	clock.Advance(5 * time.Second)
	digestOK(t, c, "k", newData)
}
