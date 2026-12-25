package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/uninstallcheck"
)

func writeFakeProcStatus(t *testing.T, procDir string, pid int, name, state string) {
	t.Helper()
	dir := filepath.Join(procDir, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := "Name:\t" + name + "\nState:\t" + state + "\n"
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func holdStateLockForPID(t *testing.T, state string, pid int) *os.File {
	t.Helper()
	path := filepath.Join(state, agentLockFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(pid)+"\n"), 0); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	})
	return f
}

// Simulates a Vast/Docker container without CAP_SYS_PTRACE: /proc/<pid>/cmdline
// and /proc/<pid>/status are readable, while readlink(/proc/<pid>/exe) and
// readdir(/proc/<pid>/fd) fail with EACCES. Because <state>/agent.lock holds an
// active exclusive flock recording the agent PID and status confirms the kernel
// comm, uninstall verifies ownership, stops the agent, and cleans identity files
// both with --keep-resources and without (the path DELETE /api/v1/nodes uses).
func TestAgentUninstallSucceedsOnRestrictedContainerWithActiveLock(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run("keep_resources="+strconv.FormatBool(keep), func(t *testing.T) {
			u, state := uninstallFixture(t)
			agentPID := fakePID(1)
			// The other fake processes must be visible to the inventory too.
			sshdPID, zombiePID, exitingPID := fakePID(2), fakePID(3), fakePID(4)
			addUninstallProcess(t, u, agentPID, u.binary, "run", "--state", state)
			writeFakeProcStatus(t, u.procDir, agentPID, "gpuworks-agent", "S (sleeping)")
			// Unrelated system process whose cmdline returns EACCES, while status
			// shows it is sshd (not gpuworks-agent).
			writeFakeProcStatus(t, u.procDir, sshdPID, "sshd", "S (sleeping)")
			// Zombie process whose exe returns ENOENT while its /proc dir remains.
			addUninstallProcess(t, u, zombiePID, u.binary, "run", "--state", state)
			writeFakeProcStatus(t, u.procDir, zombiePID, "gpuworks-agent", "Z (zombie)")
			if err := os.Remove(filepath.Join(u.procDir, strconv.Itoa(zombiePID), "exe")); err != nil {
				t.Fatal(err)
			}
			// Process that exits mid-read (ESRCH on cmdline).
			writeFakeProcStatus(t, u.procDir, exitingPID, "shortlived", "S (sleeping)")

			lockFile := holdStateLockForPID(t, state, agentPID)
			u.readlink = func(path string) (string, error) {
				if path == filepath.Join(u.procDir, strconv.Itoa(agentPID), "exe") {
					return "", &os.PathError{Op: "readlink", Path: path, Err: syscall.EACCES}
				}
				return os.Readlink(path)
			}
			u.readFile = func(path string) ([]byte, error) {
				if path == filepath.Join(u.procDir, strconv.Itoa(sshdPID), "cmdline") {
					return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
				}
				if path == filepath.Join(u.procDir, strconv.Itoa(exitingPID), "cmdline") {
					return nil, &os.PathError{Op: "read", Path: path, Err: syscall.ESRCH}
				}
				return os.ReadFile(path)
			}
			u.readDir = func(path string) ([]os.DirEntry, error) {
				if path == filepath.Join(u.procDir, strconv.Itoa(agentPID), "fd") {
					return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
				}
				return os.ReadDir(path)
			}
			var signalled []int
			u.signal = func(pid int) error {
				signalled = append(signalled, pid)
				_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
				_ = lockFile.Close()
				return os.RemoveAll(filepath.Join(u.procDir, strconv.Itoa(pid)))
			}

			var out bytes.Buffer
			d := agentUninstallDeps{
				resolve: func(string) ([]string, error) { return []string{state}, nil },
				observe: func(_ context.Context, s string) []uninstallcheck.Item {
					return linuxAgentInstallationChecklist(u, s)
				},
				remove: func(ctx context.Context, _ []string) error { return u.uninstall(ctx, state) },
			}
			args := []string{"--yes", "--json"}
			if keep {
				args = append(args, "--keep-resources")
			}
			if err := runAgentUninstall(context.Background(), args, strings.NewReader(""), &out, false, d); err != nil {
				t.Fatalf("uninstall on restricted container failed: err=%v output=%s", err, &out)
			}
			if len(signalled) != 1 || signalled[0] != agentPID {
				t.Fatalf("signalled=%v, want [%d]", signalled, agentPID)
			}
			var report agentUninstallReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatalf("parse report: %v", err)
			}
			var foundProcesses, foundListeners bool
			for _, item := range report.Checklist {
				if item.ID == "agent.safety.processes" {
					foundProcesses = true
					if item.Status != uninstallcheck.Pass {
						t.Fatalf("agent.safety.processes = %+v, want pass", item)
					}
				}
				if item.ID == "agent.listeners.observation" {
					foundListeners = true
					if item.Status != uninstallcheck.Warn {
						t.Fatalf("agent.listeners.observation = %+v, want warn under EACCES", item)
					}
				}
			}
			if !foundProcesses || !foundListeners {
				t.Fatalf("missing expected checklist items in %+v", report.Checklist)
			}
			for _, file := range []string{"identity.json", "gpuworks-agent.pid", agentLockFile} {
				if _, err := os.Stat(filepath.Join(state, file)); !os.IsNotExist(err) {
					t.Errorf("%s was not removed", file)
				}
			}
		})
	}
}

// When /proc/<pid>/exe fails with EACCES and agent.lock is NOT actively held
// by that PID, uninstall must refuse with a specific reason code, PID param,
// error detail, and manual remediation steps — even with --keep-resources.
func TestAgentUninstallReportsCodedReasonWhenRestrictedExeCannotBeVerified(t *testing.T) {
	u, state := uninstallFixture(t)
	agentPID := fakePID(1)
	addUninstallProcess(t, u, agentPID, u.binary, "run", "--state", state)
	writeFakeProcStatus(t, u.procDir, agentPID, "gpuworks-agent", "S (sleeping)")
	// Stale PID written into agent.lock without an active flock must NOT suffice.
	if err := os.WriteFile(filepath.Join(state, agentLockFile), []byte(strconv.Itoa(agentPID)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u.readlink = func(path string) (string, error) {
		if path == filepath.Join(u.procDir, strconv.Itoa(agentPID), "exe") {
			return "", &os.PathError{Op: "readlink", Path: path, Err: syscall.EACCES}
		}
		return os.Readlink(path)
	}

	var out bytes.Buffer
	removed := false
	d := agentUninstallDeps{
		resolve: func(string) ([]string, error) { return []string{state}, nil },
		observe: func(_ context.Context, s string) []uninstallcheck.Item {
			return linuxAgentInstallationChecklist(u, s)
		},
		remove: func(context.Context, []string) error { removed = true; return nil },
	}
	err := runAgentUninstall(context.Background(), []string{"--yes", "--keep-resources", "--json"}, strings.NewReader(""), &out, false, d)
	if err == nil || removed {
		t.Fatalf("unverified restricted exe was bypassed: err=%v removed=%v output=%s", err, removed, &out)
	}
	if !strings.Contains(err.Error(), "cannot be bypassed by --keep-resources") {
		t.Fatalf("unexpected error text: %v", err)
	}
	var report agentUninstallReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("parse report: %v", err)
	}
	var item uninstallcheck.Item
	for _, it := range report.Checklist {
		if it.ID == "agent.safety.processes" {
			item = it
		}
	}
	if item.Status != uninstallcheck.Unknown || item.Code != proto.ErrorUninstallAgentProcessExeUnreadable {
		t.Fatalf("agent.safety.processes = %+v, want unknown with code %s", item, proto.ErrorUninstallAgentProcessExeUnreadable)
	}
	if got, ok := item.Params["pid"].(float64); !ok || int(got) != agentPID {
		t.Fatalf("params = %#v, want pid=%d", item.Params, agentPID)
	}
	if !strings.Contains(strings.Join(item.Details, "\n"), "permission denied") {
		t.Fatalf("details = %v, want permission denied cause", item.Details)
	}
	if !strings.Contains(item.Action, "DELETE /api/v1/nodes/{uuid}?force=true") {
		t.Fatalf("action = %q, want actionable manual fallback", item.Action)
	}
}

func TestAgentUninstallReportsCodedReasonsForCmdlineAndProcDirErrors(t *testing.T) {
	t.Run("cmdline_eacces_matching_comm", func(t *testing.T) {
		u, state := uninstallFixture(t)
		pid := fakePID(1)
		writeFakeProcStatus(t, u.procDir, pid, "gpuworks-agent", "S (sleeping)")
		u.readFile = func(path string) ([]byte, error) {
			if path == filepath.Join(u.procDir, strconv.Itoa(pid), "cmdline") {
				return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
			}
			return os.ReadFile(path)
		}
		items := linuxAgentInstallationChecklist(u, state)
		var item uninstallcheck.Item
		for _, it := range items {
			if it.ID == "agent.safety.processes" {
				item = it
			}
		}
		if item.Status != uninstallcheck.Unknown || item.Code != proto.ErrorUninstallAgentProcessCmdlineUnreadable {
			t.Fatalf("item = %+v, want %s", item, proto.ErrorUninstallAgentProcessCmdlineUnreadable)
		}
		if item.Params["pid"] != pid {
			t.Fatalf("params = %#v, want pid=%d", item.Params, pid)
		}
	})

	t.Run("procdir_missing", func(t *testing.T) {
		u, state := uninstallFixture(t)
		u.procDir = filepath.Join(t.TempDir(), "no-proc")
		items := linuxAgentInstallationChecklist(u, state)
		var item uninstallcheck.Item
		for _, it := range items {
			if it.ID == "agent.safety.processes" {
				item = it
			}
		}
		if item.Status != uninstallcheck.Unknown || item.Code != proto.ErrorUninstallAgentProcDirUnreadable {
			t.Fatalf("item = %+v, want %s", item, proto.ErrorUninstallAgentProcDirUnreadable)
		}
	})
}
