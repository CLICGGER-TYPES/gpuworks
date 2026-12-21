//go:build linux

package procgroup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// killAsUID is kill(2) sent as uid, from a thread of its own.
//
// Linux keeps credentials per thread, and the raw setresuid(2) changes only the
// thread that calls it (the syscall package's Setresuid would change every
// thread of the agent, which is exactly what must not happen). The thread is
// discarded afterwards (onDiscardedThread), so nothing else runs under the
// borrowed uid. The agent's own capabilities are untouched, and no helper
// binary, `su` or `kill` is needed.
func killAsUID(uid, target int, sig syscall.Signal) (err error) {
	onDiscardedThread(func() {
		if err = setThreadUID(uid); err != nil {
			err = fmt.Errorf("switch to uid %d: %w", uid, err)
			return
		}
		err = syscall.Kill(target, sig)
	})
	return err
}

// onDiscardedThread runs fn on an OS thread that no other goroutine uses
// afterwards. The goroutine stays locked to its thread when it returns, so the
// runtime ends the thread instead of handing it back, and threads started
// meanwhile are created from the runtime's template thread, not from this one.
//
// The process's main thread is the exception: the runtime cannot end it and
// parks it forever as fn left it. Its credentials are the ones the kernel
// checks when somebody signals or inspects the agent, so a changed uid there
// would hand the agent to that user. When the goroutine lands on the main
// thread it holds it, which forces the next attempt onto another thread, and
// gives it back untouched.
func onDiscardedThread(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread() // not unlocked unless this is the main thread
		if unix.Gettid() == unix.Getpid() {
			onDiscardedThread(fn)
			runtime.UnlockOSThread()
			return
		}
		fn()
	}()
	<-done
}

// liveOwners reads owners from the real process table.
func liveOwners(target int) ([]int, bool, error) { return procOwners("/proc", target) }

// procOwners lists the real uids of the live members of what kill(2) would
// signal for target (see signaller.owners), read from procDir.
func procOwners(procDir string, target int) (uids []int, sawMember bool, err error) {
	if target > 0 {
		uid, state, err := readProcOwner(procDir, strconv.Itoa(target))
		if errors.Is(err, errProcessGone) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return addOwner(nil, uid, state), true, nil
	}
	pgid := -target
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, false, err
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		stat, err := readProcStat(procDir, entry.Name())
		if errors.Is(err, errProcessGone) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if stat.pgid != pgid {
			continue
		}
		uid, state, err := readProcOwner(procDir, entry.Name())
		if errors.Is(err, errProcessGone) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		sawMember = true
		uids = addOwner(uids, uid, state)
	}
	return uids, sawMember, nil
}

// addOwner records uid as an owner of a live process; an exited one holds
// nothing a signal could stop.
func addOwner(uids []int, uid int, state byte) []int {
	if state == 'Z' || state == 'X' || slices.Contains(uids, uid) {
		return uids
	}
	return append(uids, uid)
}

// readProcOwner reads a process's real uid and state from its status file.
func readProcOwner(procDir, pid string) (uid int, state byte, err error) {
	raw, err := os.ReadFile(filepath.Join(procDir, pid, "status"))
	if os.IsNotExist(err) {
		return 0, 0, errProcessGone
	}
	if err != nil {
		return 0, 0, err
	}
	uid, state = -1, 0
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		switch {
		case bytes.HasPrefix(line, []byte("Uid:")):
			// Uid: real effective saved filesystem
			if fields := bytes.Fields(line[len("Uid:"):]); len(fields) >= 1 {
				if n, convErr := strconv.Atoi(string(fields[0])); convErr == nil {
					uid = n
				}
			}
		case bytes.HasPrefix(line, []byte("State:")):
			if fields := bytes.Fields(line[len("State:"):]); len(fields) >= 1 {
				state = fields[0][0]
			}
		}
	}
	if uid < 0 || state == 0 {
		return 0, 0, errProcessUnreadable
	}
	return uid, state, nil
}
