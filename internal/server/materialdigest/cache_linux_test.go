//go:build linux

package materialdigest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// newRealCache is a cache over a real directory. Its clock is the wall
// clock plus offset, so a test can put a digest well after the files'
// status change times (or not).
func newRealCache(t *testing.T, offset time.Duration) (*Cache, string, *fakeClock) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	if !trustedFilesystem(int64(st.Type)) {
		t.Skipf("the test directory's filesystem (0x%x) is not one the cache trusts", st.Type)
	}
	clock := &fakeClock{now: time.Now().Add(offset)}
	c, err := New(dir, Options{Window: testW, Renewal: testR, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	return c, dir, clock
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// awaitLaterTick returns once the filesystem stamps a new file later than
// path's status change time, so a change made next lands in a later tick.
// On a kernel with coarse timestamps (one jiffy) a change in the same tick
// keeps the fingerprint. The racy rule catches that in production, but a
// clock running ahead defeats it; the same-tick case is covered by
// TestRealRacilyCleanRewrite, whose clock is real.
func awaitLaterTick(t *testing.T, path string) {
	t.Helper()
	ctime := func(p string) syscall.Timespec {
		var st syscall.Stat_t
		if err := syscall.Stat(p, &st); err != nil {
			t.Fatal(err)
		}
		return st.Ctim
	}
	was := ctime(path)
	probe := path + ".tick"
	for deadline := time.Now().Add(2 * time.Second); ; {
		write(t, probe, nil)
		now := ctime(probe)
		if err := os.Remove(probe); err != nil {
			t.Fatal(err)
		}
		if now != was {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the filesystem clock did not move past %s's status change time", path)
		}
		time.Sleep(time.Millisecond)
	}
}

// The same changes as the fake-filesystem test, on real files: each moves
// the status change time, so the next use reads.
func TestRealMetadataChangesReread(t *testing.T) {
	cases := map[string]func(t *testing.T, path string) []byte{
		"chmod": func(t *testing.T, path string) []byte {
			if err := os.Chmod(path, 0o400); err != nil {
				t.Fatal(err)
			}
			return []byte("original bytes")
		},
		"in-place rewrite": func(t *testing.T, path string) []byte {
			data := []byte("tampered bytes")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			return data
		},
		"rename over": func(t *testing.T, path string) []byte {
			data := []byte("replaced bytes")
			write(t, path+".new", data)
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
			return data
		},
		"touch": func(t *testing.T, path string) []byte {
			now := time.Now()
			if err := os.Chtimes(path, now, now); err != nil {
				t.Fatal(err)
			}
			return []byte("original bytes")
		},
		"rewrite with mtime restored": func(t *testing.T, path string) []byte {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			data := []byte("tampered bytes")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			return data
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			c, dir, clock := newRealCache(t, time.Minute)
			path := filepath.Join(dir, "trust", "file")
			original := []byte("original bytes")
			write(t, path, original)
			admit(t, c, "trust/file")
			digestOK(t, c, "trust/file", original)
			// The clock runs a minute ahead: the change below is older
			// than the next digest by more than the granularity, and it
			// lands in a later tick than the digested bytes.
			awaitLaterTick(t, path)
			want := change(t, path)
			clock.now = time.Now().Add(time.Minute)
			got, err := c.Digest(context.Background(), "trust/file", int64(len(want)))
			if err != nil {
				t.Fatal(err)
			}
			if got.ReadBytes == 0 || got.Digest != sum(want) {
				t.Fatalf("after %s: %+v, want a read of %s", name, got, sum(want))
			}
		})
	}
}

// A same-length rewrite right after the digest: the real ctime may stay in
// the same tick. The entry is racy, so the next use reads.
func TestRealRacilyCleanRewrite(t *testing.T) {
	c, dir, clock := newRealCache(t, 0)
	path := filepath.Join(dir, "k")
	write(t, path, []byte("same length A"))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	admit(t, c, "k")
	digestOK(t, c, "k", []byte("same length A"))
	if err := os.WriteFile(path, []byte("same length B"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	got, err := c.Digest(context.Background(), "k", 13)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReadBytes == 0 || got.Digest != sum([]byte("same length B")) {
		t.Fatalf("racily clean entry answered from the table: %+v", got)
	}
}

// A link at any component is refused, as the check without a cache refuses
// it; a FIFO does not block the open.
func TestRealLinksAndSpecialFiles(t *testing.T) {
	c, dir, _ := newRealCache(t, time.Minute)
	write(t, filepath.Join(dir, "real", "file"), []byte("x"))
	if err := os.Symlink("real", filepath.Join(dir, "via")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(dir, "real", "alias")); err != nil {
		t.Fatal(err)
	}
	admit(t, c, "via/file", "real/alias", "fifo", "real", "real/missing")
	for _, rel := range []string{"via/file", "real/alias"} {
		if _, err := c.Digest(context.Background(), rel, 0); !errors.Is(err, ErrNotRegular) {
			t.Fatalf("%s: err = %v, want ErrNotRegular", rel, err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Digest(context.Background(), "fifo", 0); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("fifo: err = %v", err)
	}
	if _, err := c.Digest(context.Background(), "real", 0); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("directory: err = %v", err)
	}
	if _, err := c.Digest(context.Background(), "real/missing", 0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: err = %v", err)
	}
}

// Replacing the data directory under the same path drops the table.
func TestRealRootReplacedDropsTheTable(t *testing.T) {
	c, dir, _ := newRealCache(t, time.Minute)
	data := []byte("x")
	write(t, filepath.Join(dir, "k"), data)
	admit(t, c, "k")
	digestOK(t, c, "k", data)
	moved := dir + ".old"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(moved) })
	write(t, filepath.Join(dir, "k"), data)
	if got := digestOK(t, c, "k", data); got.ReadBytes == 0 {
		t.Fatal("an entry from the old data directory answered")
	}
}
