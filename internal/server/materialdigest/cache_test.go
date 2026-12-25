package materialdigest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"
	"time"
)

// admit replaces the admission set with rels, as one admission read.
func admit(t *testing.T, c *Cache, rels ...string) {
	t.Helper()
	keys := map[string]int64{}
	for _, rel := range rels {
		keys[rel] = 0
	}
	if !c.Admit(c.BeginAdmission(), keys) {
		t.Fatal("a newer admission read was refused")
	}
}

func digestOK(t *testing.T, c *Cache, rel string, data []byte) Result {
	t.Helper()
	got, err := c.Digest(context.Background(), rel, int64(len(data)))
	if err != nil {
		t.Fatalf("digest %s: %v", rel, err)
	}
	if got.Digest != sum(data) || got.Size != int64(len(data)) {
		t.Fatalf("digest %s = %s/%d, want %s/%d", rel, got.Digest, got.Size, sum(data), len(data))
	}
	return got
}

func TestUnchangedFileIsReadOnce(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	data := []byte("master secret")
	file := ffs.put("master.key", data, written)
	admit(t, c, "master.key")
	if got := digestOK(t, c, "master.key", data); got.ReadBytes != int64(len(data)) {
		t.Fatalf("first use read %d bytes, want %d", got.ReadBytes, len(data))
	}
	for i := 0; i < 5; i++ {
		clock.Advance(time.Second)
		if got := digestOK(t, c, "master.key", data); got.ReadBytes != 0 {
			t.Fatalf("use %d read %d bytes of an unchanged file", i, got.ReadBytes)
		}
	}
	if n := file.readCount(); n != 1 {
		t.Fatalf("content reads = %d, want 1", n)
	}
	if s := c.Stats(); s.Reads != 1 || s.Hits != 5 || s.Entries != 1 {
		t.Fatalf("stats = %+v", s)
	}
}

// Every way a local trust-root file can change is caught by the next use:
// each one changes the fingerprint the cache compares.
func TestEveryMetadataChangeRereads(t *testing.T) {
	cases := map[string]func(ffs *fakeFS, file *fakeFile, at time.Time) []byte{
		"chmod": func(_ *fakeFS, file *fakeFile, at time.Time) []byte {
			file.setFP(func(fp *Fingerprint) { fp.Mode = 0o644; fp.Ctime = at.UnixNano() })
			return []byte("original bytes")
		},
		"in-place rewrite": func(_ *fakeFS, file *fakeFile, at time.Time) []byte {
			data := []byte("tampered bytes")
			file.rewrite(data, at)
			return data
		},
		"rename over": func(ffs *fakeFS, _ *fakeFile, at time.Time) []byte {
			data := []byte("replaced bytes")
			ffs.put("trust/file", data, at)
			return data
		},
		"touch": func(_ *fakeFS, file *fakeFile, at time.Time) []byte {
			file.setFP(func(fp *Fingerprint) { fp.Mtime, fp.Ctime = at.UnixNano(), at.UnixNano() })
			return []byte("original bytes")
		},
		// Rewritten, then the modification time set back: only the status
		// change time shows it. Without the ctime comparison this case
		// would answer the old digest.
		"rewrite with mtime restored": func(_ *fakeFS, file *fakeFile, at time.Time) []byte {
			data := []byte("tampered bytes")
			mtime := file.fp.Mtime
			file.rewrite(data, at)
			file.setFP(func(fp *Fingerprint) { fp.Mtime = mtime })
			return data
		},
	}
	// Each change is made once as the clocks agree, and once with the
	// filesystem's clock well behind the member's (a clock stepped back
	// after the digest): then the change's time is older than the digest,
	// the racily-clean rule cannot see it, and only the fingerprint's own
	// fields can.
	for _, skew := range []string{"clocks agree", "filesystem clock behind"} {
		for name, change := range cases {
			t.Run(skew+"/"+name, func(t *testing.T) {
				c, ffs, clock, written := newFakeCache(t, nil)
				original := []byte("original bytes")
				file := ffs.put("trust/file", original, written)
				admit(t, c, "trust/file")
				digestOK(t, c, "trust/file", original)
				clock.Advance(time.Second)
				at := clock.Now()
				if skew == "filesystem clock behind" {
					at = written.Add(10 * time.Second)
				}
				want := change(ffs, file, at)
				clock.Advance(5 * time.Second)
				got, err := c.Digest(context.Background(), "trust/file", int64(len(want)))
				if err != nil {
					t.Fatal(err)
				}
				if got.ReadBytes == 0 {
					t.Fatal("the changed file was answered from the table")
				}
				if got.Digest != sum(want) {
					t.Fatalf("digest = %s, want the current bytes' %s", got.Digest, sum(want))
				}
			})
		}
	}
}

// A file rewritten within the timestamp granularity of its digest, with the
// same length and modification time, may keep its fingerprint: such a
// digest does not stand for the file until a later read clears it.
func TestRacilyCleanDigestIsReadAgain(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	clock.now = written // the digest is taken in the same second the file was written
	data := []byte("same length A")
	file := ffs.put("k", data, written)
	admit(t, c, "k")
	digestOK(t, c, "k", data)
	tampered := []byte("same length B")
	file.rewrite(tampered, written)
	clock.Advance(time.Second)
	got, err := c.Digest(context.Background(), "k", int64(len(tampered)))
	if err != nil {
		t.Fatal(err)
	}
	if got.ReadBytes == 0 || got.Digest != sum(tampered) {
		t.Fatalf("racily clean entry answered from the table: %+v", got)
	}
	clock.Advance(3 * time.Second)
	digestOK(t, c, "k", tampered)
	clock.Advance(time.Second)
	if got := digestOK(t, c, "k", tampered); got.ReadBytes != 0 {
		t.Fatal("a clean entry was read again")
	}
}

// A change in place during the read: the open file's fstat and the re-walk
// both catch it (a mutant without the fstat survives this test on purpose).
// Nothing is recorded; the next use reads again.
func TestChangeDuringReadIsNotRecorded(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	data := []byte("trust root")
	file := ffs.put("k", data, written)
	admit(t, c, "k")
	file.duringRead = func(f *fakeFile) {
		f.setFP(func(fp *Fingerprint) { fp.Ctime = clock.Now().UnixNano() })
	}
	if _, err := c.Digest(context.Background(), "k", int64(len(data))); !errors.Is(err, ErrChanged) {
		t.Fatalf("err = %v, want ErrChanged", err)
	}
	if s := c.Stats(); s.Entries != 0 {
		t.Fatalf("a digest taken across a change was recorded: %+v", s)
	}
	clock.Advance(5 * time.Second)
	if got := digestOK(t, c, "k", data); got.ReadBytes == 0 {
		t.Fatal("the next use did not read")
	}
}

// A rename over the path during the read leaves the open file on the old
// inode, unchanged: only the re-walk of the path catches it.
func TestRenameOverDuringReadIsChanged(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	data := []byte("trust root")
	file := ffs.put("k", data, written)
	admit(t, c, "k")
	file.duringRead = func(*fakeFile) { ffs.put("k", []byte("other bytes"), clock.Now()) }
	if _, err := c.Digest(context.Background(), "k", int64(len(data))); !errors.Is(err, ErrChanged) {
		t.Fatalf("err = %v, want ErrChanged", err)
	}
	if s := c.Stats(); s.Entries != 0 {
		t.Fatalf("recorded: %+v", s)
	}
}

func TestLinkAndMissingAndSize(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	admit(t, c, "ssh/host", "k")
	ffs.link("ssh/host")
	if _, err := c.Digest(context.Background(), "ssh/host", 0); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("link: err = %v", err)
	}
	data := []byte("abc")
	file := ffs.put("k", data, written)
	if _, err := c.Digest(context.Background(), "k", 4); !errors.Is(err, ErrSizeDiffers) {
		t.Fatalf("size: err = %v", err)
	}
	if file.readCount() != 0 {
		t.Fatal("a file of the wrong length was read")
	}
	digestOK(t, c, "k", data)
	ffs.remove("k")
	if _, err := c.Digest(context.Background(), "k", 3); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: err = %v", err)
	}
	if s := c.Stats(); s.Entries != 0 {
		t.Fatalf("a missing file kept its entry: %+v", s)
	}
	for _, bad := range []string{"", "/abs", "a/../b", "a//b", "./a", "a/", "."} {
		if _, err := c.Digest(context.Background(), bad, 0); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("%q: err = %v", bad, err)
		}
	}
}

// A filesystem the cache does not trust is read on every use, still in the
// cache's context, and never recorded; it never counts as behind.
func TestUntrustedFilesystemAlwaysReads(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	ffs.untrusted = true
	data := []byte("on nfs")
	file := ffs.put("k", data, written)
	admit(t, c, "k")
	for i := 0; i < 3; i++ {
		digestOK(t, c, "k", data)
		clock.Advance(time.Second)
	}
	if file.readCount() != 3 || c.Stats().Entries != 0 {
		t.Fatalf("reads = %d, stats = %+v", file.readCount(), c.Stats())
	}
	clock.Advance(10 * testW)
	if h := c.Health(); h.State != HealthOK || h.Entries != 0 {
		t.Fatalf("an untrusted key counts as behind: %+v", h)
	}
}

// A stopped cache answers no verdict at once and reads nothing.
func TestClosedCacheAnswersNoVerdictAndReadsNothing(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	data := []byte("x")
	file := ffs.put("k", data, written)
	admit(t, c, "k")
	digestOK(t, c, "k", data)
	c.Close()
	if _, err := c.Digest(context.Background(), "k", 1); !errors.Is(err, ErrClosed) {
		t.Fatalf("digest after close: %v", err)
	}
	if _, err := c.Probe(context.Background(), "k", 1, time.Second); !errors.Is(err, ErrClosed) {
		t.Fatalf("probe after close: %v", err)
	}
	if c.Admit(c.BeginAdmission(), map[string]int64{"k": 0}) {
		t.Fatal("a closed cache took an admission")
	}
	if file.readCount() != 1 || c.Stats().Entries != 0 {
		t.Fatalf("reads = %d, stats = %+v", file.readCount(), c.Stats())
	}
}

func TestRootIdentityChangeDropsTheTable(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	data := []byte("x")
	file := ffs.put("k", data, written)
	admit(t, c, "k")
	digestOK(t, c, "k", data)
	ffs.mu.Lock()
	ffs.rootID = fileID{Dev: 1, Ino: 99}
	ffs.mu.Unlock()
	if got := digestOK(t, c, "k", data); got.ReadBytes == 0 {
		t.Fatal("an entry survived a new data directory root")
	}
	if file.readCount() != 2 {
		t.Fatalf("reads = %d", file.readCount())
	}
}

// A key outside the admission set (a data-tier file) is not read, not
// recorded and not queued: the caller reads it itself.
func TestKeyOutsideTheAdmissionSetIsTheCallers(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	data := []byte("data tier")
	file := ffs.put("material-replicas/ab/data", data, written)
	admit(t, c, "trust")
	for _, use := range []func() error{
		func() error { _, err := c.Digest(context.Background(), "material-replicas/ab/data", 0); return err },
		func() error {
			_, err := c.Probe(context.Background(), "material-replicas/ab/data", 0, time.Second)
			return err
		},
	} {
		if err := use(); !errors.Is(err, ErrNotAdmitted) {
			t.Fatalf("err = %v, want ErrNotAdmitted", err)
		}
	}
	c.refreshOnce()
	if file.readCount() != 0 || c.Stats().Entries != 0 {
		t.Fatalf("a data-tier file was read or recorded: reads %d, %+v", file.readCount(), c.Stats())
	}
}

// The admission set is replaced only by a read that started later; one that
// started earlier and came back later (a slow prefetch after a newer proof)
// is dropped. Keys that left take their entries with them.
func TestAdmissionOrderByReadStart(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	ffs.put("old", []byte("o"), written)
	ffs.put("new", []byte("n"), written)
	prefetch := c.BeginAdmission()
	proof := c.BeginAdmission()
	if !c.Admit(proof, map[string]int64{"new": 1}) {
		t.Fatal("the newer read was refused")
	}
	if c.Admit(prefetch, map[string]int64{"old": 1}) {
		t.Fatal("the earlier read replaced the set after the newer one")
	}
	if !c.Admitted("new") || c.Admitted("old") {
		t.Fatal("the set is not the newer read's")
	}
	digestOK(t, c, "new", []byte("n"))
	// A source removed from the next read: its key leaves, with its entry,
	// and nothing blocks the replacement.
	if !c.Admit(c.BeginAdmission(), map[string]int64{}) {
		t.Fatal("a read without the source was refused")
	}
	if c.Admitted("new") || c.Stats().Entries != 0 {
		t.Fatalf("the removed source's key stayed: %+v", c.Stats())
	}
}

// Ordering is by the reads' start alone: whatever clock a publisher wrote
// into its pointer, a later read replaces the set (the owner never passes
// pointer times in).
func TestAdmissionIgnoresThePublishersClock(t *testing.T) {
	c, _, _, _ := newFakeCache(t, nil)
	for i := 0; i < 5; i++ {
		// Each read names the same source with a pointer recorded earlier
		// than the last; the key encodes it, the cache never compares it.
		key := fmt.Sprintf("material-replicas/aa/v%d", 5-i)
		if !c.Admit(c.BeginAdmission(), map[string]int64{key: 1}) || !c.Admitted(key) {
			t.Fatalf("read %d was refused", i)
		}
	}
}

// A key that leaves the set while its digest is being read gets its result
// to the waiters, but no entry.
func TestResultOfAKeyThatLeftIsNotRecorded(t *testing.T) {
	c, ffs, _, written := newFakeCache(t, nil)
	data := []byte("trust root")
	file := ffs.put("k", data, written)
	file.release = make(chan struct{})
	admit(t, c, "k")
	got := make(chan error, 1)
	go func() { _, err := c.Digest(context.Background(), "k", int64(len(data))); got <- err }()
	<-file.started
	admit(t, c, "other")
	close(file.release)
	if err := <-got; err != nil {
		t.Fatalf("the waiter lost its result: %v", err)
	}
	if c.Stats().Entries != 0 {
		t.Fatal("a key no longer admitted was recorded")
	}
}

func TestSweepRunsAtMostOncePerRenewal(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	data := []byte("x")
	ffs.put("k", data, written)
	admit(t, c, "k")
	for i := 0; i < 1000; i++ {
		digestOK(t, c, "k", data)
		clock.Advance(time.Millisecond)
	}
	if s := c.Stats(); s.Sweeps != 1 {
		t.Fatalf("sweeps = %d over 1 s of lookups, want 1", s.Sweeps)
	}
	clock.Advance(testR)
	digestOK(t, c, "k", data)
	if s := c.Stats(); s.Sweeps != 2 {
		t.Fatalf("sweeps = %d after R, want 2", s.Sweeps)
	}
}

// Writing 1000 versions of a content-addressed file keeps the table at the
// current entry count: each version replaces the admission set, and the
// entries of keys that left go with it.
func TestTableFollowsTheCurrentEntries(t *testing.T) {
	c, ffs, clock, written := newFakeCache(t, nil)
	master := []byte("master")
	ffs.put("master.key", master, written)
	previous := ""
	for i := 0; i < 1000; i++ {
		data := []byte(fmt.Sprintf("hostkeys version %d", i))
		key := "material-replicas/" + sum(data)[:2] + "/" + sum(data)
		ffs.put(key, data, written)
		if previous != "" {
			ffs.remove(previous)
		}
		admit(t, c, "master.key", key)
		c.refreshOnce()
		digestOK(t, c, "master.key", master)
		digestOK(t, c, key, data)
		previous = key
		clock.Advance(testR)
		if n := c.Stats().Entries; n != 2 {
			t.Fatalf("version %d: %d entries", i, n)
		}
	}
}

func TestTrustedFilesystemIncludesOverlayAndRejectsRemote(t *testing.T) {
	for _, magic := range []int64{magicExt4, magicXFS, magicBtrfs, magicTmpfs, magicOverlay} {
		if !trustedFilesystem(magic) {
			t.Fatalf("filesystem magic 0x%x should be trusted", magic)
		}
	}
	for _, magic := range []int64{0x6969 /* NFS */, 0x65735546 /* FUSE */, 0} {
		if trustedFilesystem(magic) {
			t.Fatalf("filesystem magic 0x%x should not be trusted", magic)
		}
	}
}
