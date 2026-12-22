//go:build linux

package storagemount

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRemovalDirectoryIdentityFallsBackToInodeWhenHandleAndBirthUnavailable(t *testing.T) {
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first")
	secondPath := filepath.Join(dir, "second")
	for _, path := range []string{firstPath, secondPath} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}

	noHandle := func(string) (int32, []byte, error) {
		return 0, nil, unix.EOPNOTSUPP
	}
	noBirth := func(int) (int64, uint32, bool) {
		return 0, 0, false
	}

	identityFor := func(path string) string {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		got, err := removalDirectoryIdentityWith(f, noHandle, noBirth)
		if err != nil {
			t.Fatalf("removalDirectoryIdentityWith(%s): %v", path, err)
		}
		return got
	}

	firstID := identityFor(firstPath)
	secondID := identityFor(secondPath)
	if !strings.HasSuffix(firstID, ":inode") {
		t.Fatalf("expected :inode fallback identity, got %q", firstID)
	}
	if firstID == secondID {
		t.Fatalf("distinct directories produced identical fallback identity %q", firstID)
	}

	detachedPath := filepath.Join(dir, "detached")
	if err := os.Rename(firstPath, detachedPath); err != nil {
		t.Fatal(err)
	}
	if got := identityFor(detachedPath); got != firstID {
		t.Fatalf("same-mount rename changed :inode identity: got %q, want %q", got, firstID)
	}

	// Verify tier priority: handle > birth > inode.
	f, err := os.Open(detachedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	birthID, err := removalDirectoryIdentityWith(f, noHandle, func(int) (int64, uint32, bool) {
		return 1700000001, 42, true
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(birthID, ":birth:1700000001:42") {
		t.Fatalf("expected :birth identity, got %q", birthID)
	}
	handleID, err := removalDirectoryIdentityWith(
		f,
		func(string) (int32, []byte, error) { return 7, []byte{0xab, 0xcd}, nil },
		func(int) (int64, uint32, bool) { return 1700000001, 42, true },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(handleID, ":handle:7:abcd") {
		t.Fatalf("expected :handle identity, got %q", handleID)
	}
}
