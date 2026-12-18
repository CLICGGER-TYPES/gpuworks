//go:build linux

package selfinstall

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// restoreServiceID is the unprivileged account that finishes the restore.
const restoreServiceID = 65534

// docs/adr/0108 decision 7: a CLI rollback restores as root. Killed before it
// hands the tree back, it leaves the journal, the staged replica and the
// swapped-in replica behind; every one of them was created owned like its
// directory, so the service account finishes the restore on its next start
// without root. It needs root: GitHub's test job (first shard) runs it in
// strict mode as a test binary the runner account builds and sudo runs, as
// for the host identity root test:
//
//	go test -c -o selfinstall.test ./internal/server/selfinstall
//	sudo GPUWORKS_TEST_STRICT=1 ./selfinstall.test -test.count=1 -test.run '^TestInterruptedRootRestoreIsFinishedByTheServiceAccount$' -test.v
func TestInterruptedRootRestoreIsFinishedByTheServiceAccount(t *testing.T) {
	if os.Getenv("GPUWORKS_ROOT_RESTORE_CHILD") == "1" {
		return
	}
	if os.Geteuid() != 0 {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal("strict root restore test requires root")
		}
		t.Skip("requires root; the strict CI jobs run it explicitly")
	}
	for _, step := range []string{stepJournal, stepExtracted, stepSwapped, stepData} {
		t.Run(step, func(t *testing.T) {
			h, archive, before := replicaServiceOwnedRollbackFixture(t)
			// The tree as the service account owns it once it has been handed
			// over; the archive stays root's, mode 0600, as root wrote it.
			for _, dir := range []string{filepath.Dir(h.layout.Dir), h.layout.Dir} {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := filepath.Walk(h.layout.Dir, func(path string, info os.FileInfo, err error) error {
				if err != nil || strings.HasPrefix(path, h.layout.BackupsDir) {
					return err
				}
				return os.Lchown(path, restoreServiceID, restoreServiceID)
			}); err != nil {
				t.Fatal(err)
			}
			if err := os.Lchown(h.layout.BackupsDir, restoreServiceID, restoreServiceID); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(archive, restoreServiceID, restoreServiceID); err != nil {
				t.Fatal(err)
			}

			crashAt(t, step)
			if err := h.installer.restoreBackup(archive); err == nil || !strings.Contains(err.Error(), "killed at "+step) {
				t.Fatalf("restore err = %v, want injected crash at %s", err, step)
			}
			restoreCrash = nil
			var rootOwned []string
			_ = filepath.Walk(h.layout.DataDir, func(path string, info os.FileInfo, err error) error {
				if err == nil {
					if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != restoreServiceID {
						rootOwned = append(rootOwned, path)
					}
				}
				return nil
			})
			if len(rootOwned) != 0 {
				t.Fatalf("the interrupted root restore left entries the service account does not own: %v", rootOwned)
			}

			// The service account's next start finishes it, running a copy of
			// this test binary it can reach: the original may sit under a home
			// directory only its builder can enter.
			cmd := exec.Command(reachableTestBinary(t), "-test.run", "^TestFinishRestoreAsServiceAccount$", "-test.v")
			cmd.Dir = filepath.Dir(cmd.Path)
			cmd.Env = append(os.Environ(), "GPUWORKS_ROOT_RESTORE_CHILD=1",
				"GPUWORKS_ROOT_RESTORE_DIR="+h.layout.Dir, "GPUWORKS_ROOT_RESTORE_ARCHIVE="+archive)
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: restoreServiceID, Gid: restoreServiceID}}
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestFinishRestoreAsServiceAccount") {
				t.Fatalf("the service account could not finish the restore: %v\n%s", err, out)
			}
			assertRestored(t, h, before)
		})
	}
}

// TestInterruptedRootRestoreOnRootOwnedLayout verifies that on a root-owned
// Linux systemd layout (<dir>, <dir>/gpuworks, and <dir>/server.yaml alias
// owned by root:root 0755, while data/ and server-config/ belong to the
// service account), an interrupted root restore still creates every DataDir
// and server-config/ entry owned by the service account, holds service startup
// closed (because the service account cannot replace the root-owned binary),
// and completes cleanly when root resumes the restore.
func TestInterruptedRootRestoreOnRootOwnedLayout(t *testing.T) {
	if os.Getenv("GPUWORKS_ROOT_RESTORE_CHILD") == "1" {
		return
	}
	if os.Geteuid() != 0 {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal("strict root restore test requires root")
		}
		t.Skip("requires root; the strict CI jobs run it explicitly")
	}
	for _, step := range []string{stepJournal, stepExtracted, stepSwapped, stepData} {
		t.Run(step, func(t *testing.T) {
			h, archive, before := replicaRollbackFixture(t)
			for _, dir := range []string{filepath.Dir(h.layout.Dir), h.layout.Dir} {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// Keep <dir>, <dir>/gpuworks, and <dir>/server.yaml symlink owned
			// by root:root; hand service-writable subdirs and snapshot archive
			// to restoreServiceID.
			for _, sub := range []string{h.layout.sharedConfigDir(), h.layout.DataDir, h.layout.LogsDir, h.layout.TmpDir(), h.layout.BackupsDir} {
				if _, err := os.Lstat(sub); errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err := filepath.Walk(sub, func(path string, info os.FileInfo, err error) error {
					if err != nil {
						return err
					}
					return os.Lchown(path, restoreServiceID, restoreServiceID)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chown(archive, restoreServiceID, restoreServiceID); err != nil {
				t.Fatal(err)
			}

			crashAt(t, step)
			if err := h.installer.restoreBackup(archive); err == nil || !strings.Contains(err.Error(), "killed at "+step) {
				t.Fatalf("restore err = %v, want injected crash at %s", err, step)
			}
			restoreCrash = nil
			var rootOwned []string
			for _, sub := range []string{h.layout.DataDir, h.layout.sharedConfigDir()} {
				_ = filepath.Walk(sub, func(path string, info os.FileInfo, err error) error {
					if err == nil {
						if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != restoreServiceID {
							rootOwned = append(rootOwned, path)
						}
					}
					return nil
				})
			}
			if len(rootOwned) != 0 {
				t.Fatalf("the interrupted root restore left service-subdir entries owned by root: %v", rootOwned)
			}

			// The service account must hold startup closed because it cannot
			// write the root-owned binary in <dir>.
			cmd := exec.Command(reachableTestBinary(t), "-test.run", "^TestFinishRestoreAsServiceAccount$", "-test.v")
			cmd.Dir = filepath.Dir(cmd.Path)
			cmd.Env = append(os.Environ(), "GPUWORKS_ROOT_RESTORE_CHILD=1", "GPUWORKS_ROOT_RESTORE_EXPECT_HOLD=1",
				"GPUWORKS_ROOT_RESTORE_DIR="+h.layout.Dir, "GPUWORKS_ROOT_RESTORE_ARCHIVE="+archive)
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: restoreServiceID, Gid: restoreServiceID}}
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestFinishRestoreAsServiceAccount") {
				t.Fatalf("service account did not hold half-restored root-owned layout: %v\n%s", err, out)
			}

			// Root resumes and completes the restore cleanly while keeping
			// <dir> and <dir>/gpuworks root-owned.
			if err := h.installer.restoreBackup(archive); err != nil {
				t.Fatalf("root finish restore: %v", err)
			}
			assertRestored(t, h, before)
			for _, rootPath := range []string{h.layout.Dir, h.layout.Binary()} {
				info, err := os.Lstat(rootPath)
				if err != nil {
					t.Fatal(err)
				}
				if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
					t.Fatalf("%s lost root-owned boundary: uid=%d mode=%s", rootPath, st.Uid, info.Mode())
				}
			}
		})
	}
}

// reachableTestBinary copies the running test binary into a fresh directory
// every account can traverse, mode 0755, and returns the copy.
func reachableTestBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "selfinstall.test")
	if err := os.WriteFile(path, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestFinishRestoreAsServiceAccount is the child the root test starts as the
// service account; on its own it does nothing.
func TestFinishRestoreAsServiceAccount(t *testing.T) {
	if os.Getenv("GPUWORKS_ROOT_RESTORE_CHILD") != "1" {
		t.Skip("started by TestInterruptedRootRestoreIsFinishedByTheServiceAccount")
	}
	dir, archive := os.Getenv("GPUWORKS_ROOT_RESTORE_DIR"), os.Getenv("GPUWORKS_ROOT_RESTORE_ARCHIVE")
	if os.Geteuid() != restoreServiceID {
		t.Fatalf("running as %d", os.Geteuid())
	}
	layout := NewLayout(dir, "", "")
	guard, err := guardStartWith(layout, "v1.0.0", ModeSystemd, guardNow, Deps{FreeBytes: func(string) (uint64, error) { return 1 << 40, nil }})
	if os.Getenv("GPUWORKS_ROOT_RESTORE_EXPECT_HOLD") == "1" {
		if err == nil || !guard.Hold {
			t.Fatalf("expected held start on root-owned layout, got guard=%+v err=%v", guard, err)
		}
		return
	}
	if err != nil || guard.Finished != archive {
		t.Fatal(errors.Join(fmt.Errorf("guard = %+v", guard), err))
	}
}
