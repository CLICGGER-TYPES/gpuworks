//go:build linux || darwin

package storagemount

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemovalTargetIdentityTracksDirectoryLifetime(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	identity := func(name string) string {
		t.Helper()
		got, err := RemovalTargetIdentity(root, name)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := identity("first")
	if first == identity("second") || first == identity("absent") {
		t.Fatal("different targets yielded the same identity")
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(filepath.Join(dir, "first"), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if got := identity("first"); got != first {
		t.Fatal("metadata update changed the directory lifetime")
	}
}
