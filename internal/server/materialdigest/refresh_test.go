package materialdigest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"
	"time"
)

// The first expiry falls in [W, 2W], later ones every 2W; the refresher
// re-reads due entries earliest first and leaves the rest.
func TestExpiryFirstWithinWindowsThenEveryTwo(t *testing.T) {
	var jitters []time.Duration
	c, ffs, clock, written := newFakeCache(t, func(d time.Duration) time.Duration {
		j := time.Duration(len(jitters)) * d / 4
		jitters = append(jitters, j)
		return j
	})
	data := []byte("x")
	a, b := ffs.put("a", data, written), ffs.put("b", data, written)
	admit(t, c, "a", "b")
	start := clock.Now()
	digestOK(t, c, "a", data) // due start + W
	digestOK(t, c, "b", data) // due start + W + W/4
	c.mu.Lock()
	dueA, dueB := c.entries["a"].due, c.entries["b"].due
	c.mu.Unlock()
	if dueA != start.Add(testW) || dueB != start.Add(testW+testW/4) {
		t.Fatalf("first due = %v, %v", dueA.Sub(start), dueB.Sub(start))
	}
	clock.Advance(testW)
	c.refreshOnce()
	if a.readCount() != 2 || b.readCount() != 1 {
		t.Fatalf("reads a=%d b=%d, want only a re-read", a.readCount(), b.readCount())
	}
	c.mu.Lock()
	dueA = c.entries["a"].due
	c.mu.Unlock()
	if dueA != clock.Now().Add(2*testW) {
		t.Fatalf("later due = %v after the re-read, want 2W", dueA.Sub(clock.Now()))
	}
	// A use never reads: due entries are the refresher's.
	if got := digestOK(t, c, "b", data); got.ReadBytes != 0 {
		t.Fatal("a renewal read a due entry")
	}
}

// Due entries within the byte budget per round, and at least one; a single
// file larger than the budget is still re-read.
func TestRoundBudgetTakesAtLeastOne(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, func(time.Duration) time.Duration { return 0 })
	c.opts.RoundBytes = 64
	big, small := make([]byte, 100), make([]byte, 30)
	fb := ffs.put("big", big, written)
	admit(t, c, "big", "s1", "s2")
	digestOK(t, c, "big", big)
	clock.Advance(time.Millisecond)
	s1, s2 := ffs.put("s1", small, written), ffs.put("s2", small, written)
	digestOK(t, c, "s1", small)
	digestOK(t, c, "s2", small)
	clock.Advance(testW)
	c.refreshOnce()
	if fb.readCount() != 2 || s1.readCount() != 1 || s2.readCount() != 1 {
		t.Fatalf("round one: big %d s1 %d s2 %d, want only the oldest, larger than the budget", fb.readCount(), s1.readCount(), s2.readCount())
	}
	c.refreshOnce()
	if s1.readCount() != 2 || s2.readCount() != 2 {
		t.Fatalf("round two: s1 %d s2 %d, want both within 64 bytes", s1.readCount(), s2.readCount())
	}
}

// The proof never re-reads inline: an entry older than 3W is no answer
// (with its age and limit), the file is not read, and the probe, which may,
// re-reads it.
func TestStaleDigestIsNoAnswerForTheProof(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	data := []byte("x")
	file := ffs.put("k", data, written)
	admit(t, c, "k")
	digestOK(t, c, "k", data)
	for elapsed := testR; elapsed < 3*testW; elapsed += testR {
		clock.Advance(testR)
		if got := digestOK(t, c, "k", data); got.ReadBytes != 0 {
			t.Fatalf("read at %v", elapsed)
		}
	}
	clock.Advance(testR)
	_, err := c.Digest(context.Background(), "k", 1)
	var stale *StaleError
	if !errors.As(err, &stale) || !errors.Is(err, ErrStale) || stale.Limit != 3*testW || stale.Age < 3*testW || stale.Path != "k" {
		t.Fatalf("err = %v, want a StaleError past 3W", err)
	}
	if file.readCount() != 1 {
		t.Fatal("the proof read a stale entry inline")
	}
	got, err := c.Probe(context.Background(), "k", 1, time.Minute)
	if err != nil || got.ReadBytes == 0 || file.readCount() != 2 {
		t.Fatalf("probe = %+v %v, reads %d", got, err, file.readCount())
	}
}

// renewalsUntilSeen runs the refresher and a use of every file every R and
// reports when the corruption of corrupted was first seen, and the oldest
// digest age a use met.
func renewalsUntilSeen(t *testing.T, c *Cache, clock *fakeClock, files map[string][]byte, corrupted string, limit time.Duration) (time.Duration, time.Duration) {
	t.Helper()
	start := clock.Now()
	var maxAge time.Duration
	for clock.Now().Sub(start) <= limit {
		c.refreshOnce()
		for key, data := range files {
			got, err := c.Digest(context.Background(), key, int64(len(data)))
			if err != nil {
				t.Fatalf("%s at %v: %v", key, clock.Now().Sub(start), err)
			}
			if key == corrupted && got.Digest != sum(data) {
				return clock.Now().Sub(start), maxAge
			}
		}
		c.mu.Lock()
		for _, e := range c.entries {
			maxAge = max(maxAge, clock.Now().Sub(e.digestedAt))
		}
		c.mu.Unlock()
		clock.Advance(testR)
	}
	return -1, maxAge
}

// Silent corruption (bytes change, metadata does not) is found within
// 2W + ceil(bytes / budget) * R + R.
func TestSilentCorruptionIsFoundWithinTheBound(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, func(d time.Duration) time.Duration { return d - time.Nanosecond })
	c.opts.RoundBytes = 1 << 10
	files := map[string][]byte{}
	var total int64
	var keys []string
	for i := 0; i < 8; i++ {
		data := make([]byte, 400)
		data[0] = byte(i)
		key := fmt.Sprintf("f%d", i)
		files[key] = data
		keys = append(keys, key)
		total += int64(len(data))
		ffs.put(key, data, written)
	}
	admit(t, c, keys...)
	for key, data := range files {
		digestOK(t, c, key, data)
	}
	ffs.files["f3"].corrupt()
	bound := 2*testW + time.Duration((total+c.opts.RoundBytes-1)/c.opts.RoundBytes)*testR + testR
	seen, _ := renewalsUntilSeen(t, c, clock, files, "f3", bound+testR)
	if seen < 0 || seen > bound {
		t.Fatalf("corruption seen after %v, bound %v", seen, bound)
	}
}

// With more bytes than the budget re-reads per window, the entries past
// 2.5W go first, outside the budget, so no use meets one past 3W.
func TestEntriesPastWarnGoFirstAndNoneOutlivesThreeWindows(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, func(time.Duration) time.Duration { return 0 })
	c.opts.RoundBytes = 100
	files := map[string][]byte{}
	var keys []string
	for i := 0; i < 30; i++ {
		data := make([]byte, 100) // 3000 bytes, 30 rounds of budget
		data[0] = byte(i)
		key := fmt.Sprintf("f%02d", i)
		files[key] = data
		keys = append(keys, key)
		ffs.put(key, data, written)
	}
	admit(t, c, keys...)
	_, maxAge := renewalsUntilSeen(t, c, clock, files, "", 20*testW)
	if maxAge >= 3*testW {
		t.Fatalf("a use met an entry %v old (3W = %v)", maxAge, 3*testW)
	}
}

// The prefetch: once admitted, every key without an entry is read, one at a
// time, without waiting for a use and outside the budget; data-tier keys
// are never among them.
func TestRefresherPrefetchesTheAdmittedKeys(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	c.opts.RoundBytes = 1
	var files []*fakeFile
	var keys []string
	for i := 0; i < 4; i++ {
		key := fmt.Sprintf("material-replicas/0%d/t", i)
		files = append(files, ffs.put(key, make([]byte, 100), written))
		keys = append(keys, key)
	}
	data := ffs.put("material-replicas/ff/data", make([]byte, 100), written)
	admitted := 0
	c.Start(func(context.Context) error {
		admitted++
		admit(t, c, keys...)
		return nil
	})
	deadline := time.Now().Add(5 * time.Second)
	for c.Stats().Entries < 4 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	c.Close()
	<-c.stopped
	for i, f := range files {
		if f.readCount() != 1 {
			t.Fatalf("key %d read %d times", i, f.readCount())
		}
	}
	if data.readCount() != 0 || admitted != 1 {
		t.Fatalf("data tier read %d, admissions %d", data.readCount(), admitted)
	}
}

// The refresher asks for an admission until one succeeds.
func TestRefresherRetriesTheAdmissionRead(t *testing.T) {
	c, _, _, _ := newFakeCache(t, nil)
	c.opts.Renewal = time.Millisecond
	calls := make(chan int, 10)
	n := 0
	c.Start(func(context.Context) error {
		n++
		calls <- n
		if n < 3 {
			return errors.New("store not ready")
		}
		admit(t, c)
		return nil
	})
	for want := 1; want <= 3; want++ {
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("call %d, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("admission call %d never came", want)
		}
	}
	time.Sleep(20 * time.Millisecond)
	c.Close()
	<-c.stopped
	if n != 3 {
		t.Fatalf("admission read %d times, want 3", n)
	}
}

// Health: behind past 2.5W, stale past 3W, back to ok after a re-read; the
// owner is told on each change, with the state's start.
func TestHealthAndNotify(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	var told []Health
	c.opts.Notify = func(h Health) { told = append(told, h) }
	data := make([]byte, 10)
	ffs.put("k", data, written)
	admit(t, c, "k")
	digestOK(t, c, "k", data)
	c.notify()
	clock.Advance(testW*5/2 + time.Second)
	h := c.Health()
	if h.State != HealthBehind || h.Warn != testW*5/2 || h.Limit != 3*testW || h.Entries != 1 || h.Bytes != 0 || h.Since != clock.Now() {
		t.Fatalf("health = %+v", h)
	}
	c.notify()
	clock.Advance(testW / 2)
	c.notify()
	if len(told) != 2 || told[0].State != HealthBehind || told[1].State != HealthStale || !told[1].Since.Equal(told[0].Since) {
		t.Fatalf("told = %+v", told)
	}
	// The proof still asks for it (and gets no answer), so it is not swept.
	if _, err := c.Digest(context.Background(), "k", int64(len(data))); !errors.Is(err, ErrStale) {
		t.Fatalf("a digest past 3W: %v, want ErrStale", err)
	}
	c.refreshOnce()
	c.notify()
	if len(told) != 3 || told[2].State != HealthOK || !told[2].Since.IsZero() || told[2].ReadBytesPerSecond <= 0 {
		t.Fatalf("told = %+v", told)
	}
}

// Every read goes through posix_fadvise.
func TestReadsAreAdvised(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	ffs.put("k", []byte("x"), written)
	admit(t, c, "k")
	digestOK(t, c, "k", []byte("x"))
	ffs.mu.Lock()
	defer ffs.mu.Unlock()
	if ffs.advised != 1 {
		t.Fatalf("advised %d reads, want 1", ffs.advised)
	}
}

// An entry no proof or probe used for 2W leaves the table at the
// refresher's next round, even with no use coming to sweep it; the
// refresher's own re-reads do not count as a use, and it does not read the
// swept key again until a use asks for it.
func TestUnusedEntryIsSweptWhateverTheRefresherReads(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	data := []byte("x")
	used, idle := ffs.put("used", data, written), ffs.put("idle", data, written)
	admit(t, c, "used", "idle")
	c.refreshOnce() // the prefetch
	if used.readCount() != 1 || idle.readCount() != 1 {
		t.Fatalf("prefetch reads used=%d idle=%d", used.readCount(), idle.readCount())
	}
	for clock.Now().Before(written.Add(time.Minute + 3*testW)) {
		clock.Advance(testR)
		c.refreshOnce()
		c.mu.Lock()
		_, held := c.entries["used"]
		c.mu.Unlock()
		if held {
			// Only the used key is asked for, as the proof would.
			digestOK(t, c, "used", data)
		}
	}
	c.mu.Lock()
	_, usedHeld := c.entries["used"]
	_, idleHeld := c.entries["idle"]
	c.mu.Unlock()
	if !usedHeld || idleHeld {
		t.Fatalf("after 3W: used held %v, idle held %v; want only the used entry", usedHeld, idleHeld)
	}
	reads := idle.readCount()
	for range 4 {
		clock.Advance(testW)
		c.refreshOnce()
		digestOK(t, c, "used", data)
	}
	if idle.readCount() != reads {
		t.Fatalf("the refresher read the swept key %d more times", idle.readCount()-reads)
	}
	if h := c.Health(); h.State != HealthOK {
		t.Fatalf("a swept key counts as behind: %+v", h)
	}
	// A use asks for it again: read, and back in the table.
	if got := digestOK(t, c, "idle", data); got.ReadBytes == 0 {
		t.Fatal("the swept key was answered without a read")
	}
}

// An admitted key with no regular file (a consumer path not installed yet,
// a copy not received) has no entry and does not count as behind, however
// long it stays missing; once the file is there the refresher digests it
// and it counts again.
func TestAbsentKeyIsNotBehindUntilItAppears(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	data := make([]byte, 10)
	ffs.put("present", data, written)
	admit(t, c, "present", "absent")
	for i := 0; i < 12; i++ {
		c.refreshOnce()
		digestOK(t, c, "present", data)
		clock.Advance(testR)
	}
	if h := c.Health(); h.State != HealthOK || h.Entries != 1 || h.Bytes != 0 {
		t.Fatalf("after %v with one key missing: %+v, want ok over the present key", 12*testR, h)
	}
	if _, err := c.Digest(context.Background(), "absent", 0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the missing key: %v, want not exist", err)
	}
	later := []byte("installed later")
	ffs.put("absent", later, clock.Now().Add(-time.Minute))
	c.refreshOnce()
	c.mu.Lock()
	e := c.entries["absent"]
	c.mu.Unlock()
	if e == nil || e.digest != sum(later) {
		t.Fatalf("the refresher did not digest the key once its file appeared: %+v", e)
	}
	if h := c.Health(); h.State != HealthOK || h.Entries != 2 {
		t.Fatalf("after the file appeared: %+v, want both keys counted", h)
	}
	// A link put where the file was counts as absent too.
	ffs.link("absent")
	if _, err := c.Digest(context.Background(), "absent", 0); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("a link: %v", err)
	}
	for i := 0; i < 12; i++ {
		clock.Advance(testR)
		c.refreshOnce()
		digestOK(t, c, "present", data)
	}
	if h := c.Health(); h.State != HealthOK || h.Entries != 1 {
		t.Fatalf("a link at the path: %+v, want only the present key counted", h)
	}
}

// Cold start: the table is empty and the refresher's prefetch is reading a
// slow file. Until that read ends, the holder's probe of it answers
// ErrPending after its wait (a 503 with no verdict), and a proof's local
// check waits within its own deadline and gets no answer rather than a
// finding; neither starts a second read. Once the prefetch has read it, both
// answer from the table (ADR 0109 decision 10, amendment of 2026-12-12).
func TestColdStartAnswersNothingUntilThePrefetchIsRead(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	t.Cleanup(c.Close)
	data := []byte("trust-root bytes read slowly")
	file := ffs.put("k", data, written)
	file.release = make(chan struct{})
	c.Start(func(context.Context) error {
		admit(t, c, "k")
		return nil
	})
	select {
	case <-file.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresher did not prefetch the admitted key")
	}
	for range 3 {
		if _, err := c.Probe(context.Background(), "k", 0, 20*time.Millisecond); !errors.Is(err, ErrPending) {
			t.Fatalf("a holder probe during the prefetch: %v, want ErrPending", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := c.Digest(ctx, "k", int64(len(data)))
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a proof's check during the prefetch: %v, want its own deadline", err)
		}
	}
	if h := c.Health(); h.State != HealthOK {
		t.Fatalf("health during a fresh prefetch: %+v", h)
	}
	close(file.release)
	deadline := time.Now().Add(5 * time.Second)
	for c.Stats().Entries < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	got, err := c.Probe(context.Background(), "k", 0, 20*time.Millisecond)
	if err != nil || got.Digest != sum(data) {
		t.Fatalf("a holder probe after the prefetch: %+v %v", got, err)
	}
	digestOK(t, c, "k", data)
	if n := file.readCount(); n != 1 {
		t.Fatalf("the file was read %d times, want the prefetch's one", n)
	}
}
