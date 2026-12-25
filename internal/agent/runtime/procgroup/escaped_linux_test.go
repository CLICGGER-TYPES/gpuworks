//go:build linux

package procgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// A descendant that moves into its own session/process group (setsid) and
// ignores SIGTERM must still be terminated and reaped by Stop even after the
// workload leader exits on SIGTERM and reparents the descendant to the agent.
func TestStopTerminatesAndReapsDescendantThatEscapesWithSetsid(t *testing.T) {
	if !procShowsAllPIDs() {
		t.Skip("unrestricted procfs required")
	}
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid binary required")
	}
	tr := &Tracker{Dir: t.TempDir(), KillWait: 5 * time.Second}
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	readyFile := filepath.Join(dir, "ready")

	// Leader starts in its own session (like udocker/runveil) and spawns a
	// child in a brand-new session via setsid. The child ignores SIGTERM while
	// the leader exits immediately on SIGTERM (mimicking PRoot dying on
	// SIGTERM and reparenting an escaped engine process to the agent).
	script := fmt.Sprintf(`setsid /bin/sh -c 'trap "" TERM; printf %%s "$$" > %s; : > %s; while :; do sleep 0.05; done' & while [ ! -e %s ]; do sleep 0.02; done; exec sleep 300`, childFile, readyFile, readyFile)
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := tr.Track("serving", cmd, nil); err != nil {
		t.Fatal(err)
	}
	child := readPIDFile(t, childFile)
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = syscall.Kill(-child, syscall.SIGKILL)
		_ = syscall.Kill(child, syscall.SIGKILL)
		tr.awaitReap(context.Background(), "serving")
	})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("escaped child never became ready")
		}
	}
	childStat, err := readProcStat("/proc", strconv.Itoa(child))
	if err != nil {
		t.Fatalf("read child stat: %v", err)
	}
	if childStat.pgid == cmd.Process.Pid || childStat.sid == cmd.Process.Pid {
		t.Fatalf("child did not escape session/group: child pgid=%d sid=%d leader=%d", childStat.pgid, childStat.sid, cmd.Process.Pid)
	}

	began := time.Now()
	if err := tr.Stop(context.Background(), "serving", 200*time.Millisecond); err != nil {
		t.Fatalf("Stop with escaped setsid child: %v", err)
	}
	if elapsed := time.Since(began); elapsed < 200*time.Millisecond {
		t.Fatalf("Stop returned after %s before escalating to SIGKILL on escaped child", elapsed)
	}
	if err := syscall.Kill(child, 0); !errors.Is(err, syscall.ESRCH) {
		stat, _ := readProcStat("/proc", strconv.Itoa(child))
		t.Fatalf("escaped child %d survived Stop: kill(0)=%v state=%c ppid=%d", child, err, stat.state, stat.ppid)
	}
	assertGroupGone(t, cmd.Process.Pid)
}

// If an escaped descendant remains uninterruptible (D state) after SIGKILL
// even though the main group has already exited, Stop must report ErrNotDrained
// rather than reporting the workload stopped.
func TestStopReportsErrNotDrainedWhenEscapedDescendantStaysInDState(t *testing.T) {
	tr := &Tracker{Dir: t.TempDir(), KillWait: 100 * time.Millisecond}
	leader := start(t, tr, "serving", "exec sleep 30")
	escapedMember := procMember{pid: 424242, pgid: 424242, start: 999}
	var gotSIGTERM, gotSIGKILL bool
	escapedWorking := true
	probe := groupProbe{
		stillWorking: func(int) bool { return false },
		reap:         func(int) int { return 0 },
		discover: func(pgid int) []procMember {
			if pgid == leader.Process.Pid {
				return []procMember{escapedMember}
			}
			return nil
		},
		memberStatus: func(m procMember) (bool, bool) {
			if m.pid != escapedMember.pid {
				return false, false
			}
			return true, escapedWorking
		},
		signalMember: func(m procMember, _ int, sig syscall.Signal) error {
			if m.pid == escapedMember.pid {
				if sig == syscall.SIGTERM {
					gotSIGTERM = true
				}
				if sig == syscall.SIGKILL {
					gotSIGKILL = true
				}
			}
			return nil
		},
		reapEscaped: func(map[int]procMember) int { return 0 },
	}

	err := tr.stop(context.Background(), "serving", 50*time.Millisecond, probe)
	if !errors.Is(err, ErrNotDrained) {
		t.Fatalf("Stop with working escaped descendant = %v, want ErrNotDrained", err)
	}
	if !gotSIGTERM || !gotSIGKILL {
		t.Fatalf("signals delivered to escaped descendant: sigterm=%v sigkill=%v, want both", gotSIGTERM, gotSIGKILL)
	}
}

func TestEscapedGroupMembersDiscoversPPIDSessionAndTracerPid(t *testing.T) {
	proc := t.TempDir()
	const (
		selfPID  = 50
		rootPGID = 100
	)
	writeProc := func(pid, ppid, pgid, sid, tracer int) {
		t.Helper()
		dir := filepath.Join(proc, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		stat := fmt.Sprintf("%d (proc) S %d %d %d 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 %d 1000 10\n", pid, ppid, pgid, sid, pid*10)
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
		if tracer > 0 {
			status := fmt.Sprintf("Name:\tproc\nState:\tS (sleeping)\nTracerPid:\t%d\n", tracer)
			if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Self (agent) in its own session/group 50.
	writeProc(selfPID, 1, selfPID, selfPID, 0)
	// Workload leader (PRoot) started with Setsid: pid=100, pgid=100, sid=100.
	writeProc(rootPGID, selfPID, rootPGID, rootPGID, 0)
	// Normal child in the same group (NOT escaped).
	writeProc(101, rootPGID, rootPGID, rootPGID, 0)
	// Child that called setpgid(0,0): same session 100, new pgid 102, reparented to agent.
	writeProc(102, selfPID, 102, rootPGID, 0)
	// Child that called setsid(): new pgid 103, new sid 103, parent still 101.
	writeProc(103, 101, 103, 103, 0)
	// Grandchild double-forked inside escaped session 103 (reparented to agent).
	writeProc(104, selfPID, 103, 103, 0)
	// Double-forked + setsid PRoot tracee: ppid=1, pgid=105, sid=105, TracerPid=100.
	writeProc(105, 1, 105, 105, rootPGID)
	// Unrelated process in agent's session and another unrelated workload.
	writeProc(200, selfPID, selfPID, selfPID, 0)
	writeProc(300, selfPID, 300, 300, 0)

	got := escapedGroupMembers(proc, rootPGID, selfPID)
	var pids []int
	for _, m := range got {
		pids = append(pids, m.pid)
	}
	want := []int{102, 103, 104, 105}
	if !slices.Equal(pids, want) {
		t.Fatalf("escapedGroupMembers = %v, want %v", pids, want)
	}
}

// A Setpgid-only workload (such as a pre-upgrade udocker workload or hostproc)
// inherits an ancestor session that may also be shared by unrelated sibling
// workloads. Stopping one workload must never expand into that inherited
// session and kill a sibling workload, and invalid rootPGID or unreadable
// self stat must fail closed.
func TestEscapedGroupMembersDoesNotPoisonInheritedSessionSiblings(t *testing.T) {
	proc := t.TempDir()
	const (
		selfPID  = 50
		rootPGID = 100
	)
	writeProc := func(pid, ppid, pgid, sid int) {
		t.Helper()
		dir := filepath.Join(proc, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		stat := fmt.Sprintf("%d (proc) S %d %d %d 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 %d 1000 10\n", pid, ppid, pgid, sid, pid*10)
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Self (restarted agent) in its own session 50.
	writeProc(selfPID, 1, selfPID, selfPID)
	// Setpgid-only workload 100 inherited ancestor session 40.
	writeProc(rootPGID, 40, rootPGID, 40)
	// Unrelated sibling workload 300 also inherited ancestor session 40.
	writeProc(300, 40, 300, 40)
	// Escaped child of 100 that created its own session 103 must still be found.
	writeProc(103, rootPGID, 103, 103)

	got := escapedGroupMembers(proc, rootPGID, selfPID)
	var pids []int
	for _, m := range got {
		pids = append(pids, m.pid)
	}
	if want := []int{103}; !slices.Equal(pids, want) {
		t.Fatalf("escapedGroupMembers = %v, want %v (must not include sibling 300 from inherited session 40)", pids, want)
	}

	if got := escapedGroupMembers(proc, 1, selfPID); len(got) != 0 {
		t.Fatalf("escapedGroupMembers(rootPGID=1) = %v, want empty", got)
	}
	if got := escapedGroupMembers(proc, rootPGID, 9999); len(got) != 0 {
		t.Fatalf("escapedGroupMembers(missing self) = %v, want empty (fail closed)", got)
	}
}
