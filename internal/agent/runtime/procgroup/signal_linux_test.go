//go:build linux

package procgroup

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// writeFakeProc describes one process in a fake procfs.
func writeFakeProc(t *testing.T, procDir string, pid, pgid int, state byte, uid int) {
	t.Helper()
	dir := filepath.Join(procDir, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := fmt.Sprintf("%d (workload) %c 1 %d %d 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 100 0 0\n", pid, state, pgid, pgid)
	status := fmt.Sprintf("Name:\tworkload\nState:\t%c (x)\nUid:\t%d\t%d\t%d\t%d\nGid:\t%d\t%d\t%d\t%d\n", state, uid, uid, uid, uid, uid, uid, uid, uid)
	for name, body := range map[string]string{"stat": stat, "status": status} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProcOwnersReadsTheLiveMembersOfAGroup(t *testing.T) {
	proc := t.TempDir()
	writeFakeProc(t, proc, 100, 100, 'S', 1000) // leader
	writeFakeProc(t, proc, 101, 100, 'R', 1000) // same uid worker
	writeFakeProc(t, proc, 102, 100, 'S', 2000) // another uid
	writeFakeProc(t, proc, 103, 100, 'Z', 3000) // exited: not an owner
	writeFakeProc(t, proc, 200, 200, 'S', 4000) // another group
	uids, saw, err := procOwners(proc, -100)
	if err != nil {
		t.Fatal(err)
	}
	if !saw || !reflect.DeepEqual(uids, []int{1000, 2000}) {
		t.Fatalf("owners = %v saw=%v, want [1000 2000]", uids, saw)
	}
}

func TestProcOwnersOfAGroupOfExitedProcessesHasNoOwner(t *testing.T) {
	proc := t.TempDir()
	writeFakeProc(t, proc, 100, 100, 'Z', 1000)
	uids, saw, err := procOwners(proc, -100)
	if err != nil || !saw || len(uids) != 0 {
		t.Fatalf("owners = %v saw=%v err=%v", uids, saw, err)
	}
}

func TestProcOwnersOfAMissingGroupSeesNoMember(t *testing.T) {
	proc := t.TempDir()
	writeFakeProc(t, proc, 200, 200, 'S', 4000)
	if uids, saw, err := procOwners(proc, -100); err != nil || saw || len(uids) != 0 {
		t.Fatalf("owners = %v saw=%v err=%v", uids, saw, err)
	}
	if uids, saw, err := procOwners(proc, 100); err != nil || saw || len(uids) != 0 {
		t.Fatalf("single process: owners = %v saw=%v err=%v", uids, saw, err)
	}
}

func TestProcOwnersOfOneProcess(t *testing.T) {
	proc := t.TempDir()
	writeFakeProc(t, proc, 100, 50, 'S', 1000)
	uids, saw, err := procOwners(proc, 100)
	if err != nil || !saw || !reflect.DeepEqual(uids, []int{1000}) {
		t.Fatalf("owners = %v saw=%v err=%v", uids, saw, err)
	}
}

func TestProcOwnersRefusesAStatusItCannotParse(t *testing.T) {
	proc := t.TempDir()
	writeFakeProc(t, proc, 100, 100, 'S', 1000)
	if err := os.WriteFile(filepath.Join(proc, "100", "status"), []byte("Name:\tx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := procOwners(proc, -100); err == nil {
		t.Fatal("an unreadable owner was reported as none")
	}
}

// The real syscall path as far as an unprivileged test can take it: the
// thread takes the caller's own uid (a no-op change), signals a real process
// and leaves every other thread's identity alone.
func TestKillAsUIDSignalsARealProcessAndKeepsTheAgentsIdentity(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	if err := killAsUID(os.Geteuid(), cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatalf("killAsUID: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the signal was not delivered")
	}
	if got := syscall.Geteuid(); got != os.Geteuid() {
		t.Fatalf("euid after the call = %d", got)
	}
}

func TestKillAsUIDReportsAnUnavailableSwitch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may switch to any uid")
	}
	err := killAsUID(0, os.Getpid(), 0)
	if err == nil {
		t.Skip("this process holds CAP_SETUID")
	}
	if !errors.Is(err, syscall.EPERM) {
		t.Fatalf("err = %v, want the switch's EPERM", err)
	}
}

// A uid switched on the main thread would stay there for the life of the
// agent: the runtime parks that thread instead of ending it.
func TestOnDiscardedThreadNeverUsesTheMainThread(t *testing.T) {
	var wg sync.WaitGroup
	tids := make(chan int, 2000)
	for range cap(tids) {
		wg.Go(func() {
			onDiscardedThread(func() { tids <- unix.Gettid() })
		})
	}
	wg.Wait()
	close(tids)
	ran := 0
	for tid := range tids {
		ran++
		if tid == unix.Getpid() {
			t.Fatal("the work ran on the process's main thread")
		}
	}
	if ran != 2000 {
		t.Fatalf("ran %d times, want 2000", ran)
	}
}
