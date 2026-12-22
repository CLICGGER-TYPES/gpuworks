//go:build linux && dqlite

package materials

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// awaitLaterFileTick returns once the filesystem stamps a new file later
// than path's status change time, so a change made next lands in a later
// tick than the bytes the cache digested. On a kernel with coarse
// timestamps (one jiffy) a rewrite in the same tick keeps the fingerprint.
// The racy rule catches that in production, but these tests run their clock
// a minute ahead, which defeats it; the same-tick case is covered by
// materialdigest's TestRealRacilyCleanRewrite, whose clock is real.
func awaitLaterFileTick(t *testing.T, path string) {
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
		if err := os.WriteFile(probe, nil, 0o600); err != nil {
			t.Fatal(err)
		}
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
