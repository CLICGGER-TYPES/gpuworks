package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/proto"
)

const agentUnitPath = "/etc/systemd/system/gpuworks-agent.service"

type linuxUninstaller struct {
	binary, procDir, unitPath string
	run                       func(context.Context, ...string) error
	signal                    func(int) error
	readFile                  func(string) ([]byte, error)
	readlink                  func(string) (string, error)
	readDir                   func(string) ([]os.DirEntry, error)
}

func (u linuxUninstaller) readProcFile(path string) ([]byte, error) {
	if u.readFile != nil {
		return u.readFile(path)
	}
	return os.ReadFile(path)
}

func (u linuxUninstaller) readProcLink(path string) (string, error) {
	if u.readlink != nil {
		return u.readlink(path)
	}
	return os.Readlink(path)
}

func (u linuxUninstaller) uninstall(ctx context.Context, state string) error {
	unit, err := os.ReadFile(u.unitPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read agent service: %w", err)
	}
	unitState := unitStateDir(string(unit))
	if state == "" {
		state = unitState
		if state == "" {
			state = defaultStateDir()
		}
	}
	state, err = filepath.Abs(state)
	if err != nil {
		return err
	}
	// The unit is this installation's only when it runs from this state
	// directory. A host can run several agents — the unit for one, nohup
	// agents from other directories — so another directory's unit is left
	// running and only this directory's agent is stopped.
	ownUnit := len(unit) > 0 && unitState != "" && filepath.Clean(unitState) == state
	if len(unit) > 0 && unitState == "" {
		return fmt.Errorf("agent service names no state directory; refusing to guess whether it is %s", state)
	}
	if ownUnit {
		if err := u.validateUnit(unit); err != nil {
			return err
		}
		if err := u.run(ctx, "disable", "--now", "gpuworks-agent.service"); err != nil {
			return err
		}
	}
	pids, err := u.processes(state)
	if err != nil {
		return err
	}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !u.matches(pid, state) {
			continue
		}
		if err := u.signal(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("stop agent process %d: %w", pid, err)
		}
	}
	if err := u.waitStopped(ctx, state); err != nil {
		return err
	}
	if ownUnit {
		if err := removeIfPresent(u.unitPath); err != nil {
			return err
		}
		if err := u.run(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	for _, file := range []string{"identity.json", "gpuworks-agent.pid", agentLockFile, agentconf.FileName} {
		if err := removeIfPresent(filepath.Join(state, file)); err != nil {
			return err
		}
	}
	return nil
}

func unitStateDir(unit string) string {
	for _, line := range strings.Split(unit, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "ExecStart=") {
			continue
		}
		match := regexp.MustCompile(`(?:^|\s)--state(?:=|\s+)(?:"([^"]+)"|'([^']+)'|([^\s;]+))`).FindStringSubmatch(line)
		if len(match) == 0 {
			continue
		}
		for _, value := range match[1:] {
			if value != "" {
				return value
			}
		}
	}
	return ""
}

type processInventoryError struct {
	code   string
	pid    int
	detail string
	err    error
}

func (e *processInventoryError) Error() string {
	if e.pid > 0 {
		return fmt.Sprintf("process %d inventory failed (%s): %s", e.pid, e.code, e.detail)
	}
	return fmt.Sprintf("process inventory failed (%s): %s", e.code, e.detail)
}

func (e *processInventoryError) Unwrap() error { return e.err }

func (u linuxUninstaller) processes(state string) ([]int, error) {
	entries, err := os.ReadDir(u.procDir)
	if err != nil {
		return nil, &processInventoryError{
			code:   proto.ErrorUninstallAgentProcDirUnreadable,
			detail: safeOSError(err),
			err:    err,
		}
	}
	wantComm := expectedProcessComm(u.binary)
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join(u.procDir, entry.Name())
		data, err := u.readProcFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			if u.isProcessGone(dir, err) {
				continue // Process exited or became a zombie during scan.
			}
			// In restricted containers (e.g. Vast/Docker with dropped
			// CAP_SYS_PTRACE or hardened procfs), reading another process's
			// cmdline can fail with EACCES/EPERM even when /proc/<pid>/status
			// is readable. Skip only if status positively rules out an agent
			// binary and the state lock is not held by this PID.
			if errors.Is(err, os.ErrPermission) && u.canRuleOutRestrictedProcess(dir, pid, state, wantComm) {
				continue
			}
			return nil, &processInventoryError{
				code:   proto.ErrorUninstallAgentProcessCmdlineUnreadable,
				pid:    pid,
				detail: "cmdline: " + safeOSError(err),
				err:    err,
			}
		}
		if agentRunArgs(data, u.binary, state) {
			matched, verifyErr := u.verifyProcessBinary(dir, pid, state, wantComm)
			if verifyErr != nil {
				return nil, verifyErr
			}
			if matched && u.matches(pid, state) {
				pids = append(pids, pid)
			}
		}
	}
	return pids, nil
}

func (u linuxUninstaller) matches(pid int, state string) bool {
	dir := filepath.Join(u.procDir, strconv.Itoa(pid))
	data, err := u.readProcFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return false
	}
	if !agentRunArgs(data, u.binary, state) {
		return false
	}
	if u.isExitedProcess(dir) {
		return false
	}
	matched, err := u.verifyProcessBinary(dir, pid, state, expectedProcessComm(u.binary))
	return err == nil && matched
}

// verifyProcessBinary confirms that pid runs u.binary. Normally /proc/<pid>/exe
// proves it directly. In containers without CAP_SYS_PTRACE (such as Vast/Docker
// containers), readlink(/proc/<pid>/exe) fails with EACCES/EPERM even when
// cmdline and status are readable; in that case, an active exclusive flock on
// <state>/agent.lock recording pid together with matching kernel comm proves
// ownership without relaxing verification for unrelated processes.
func (u linuxUninstaller) verifyProcessBinary(dir string, pid int, state, wantComm string) (bool, error) {
	exe, err := u.readProcLink(filepath.Join(dir, "exe"))
	if err == nil {
		return sameAgentBinary(strings.TrimSuffix(exe, " (deleted)"), u.binary), nil
	}
	if u.isProcessGone(dir, err) {
		return false, nil
	}
	if errors.Is(err, os.ErrPermission) {
		name, stateCode, ok := u.readProcStatusIdentity(dir)
		if !ok {
			if _, gone := os.Stat(dir); os.IsNotExist(gone) {
				return false, nil
			}
		} else {
			if stateCode == 'Z' || stateCode == 'X' {
				return false, nil
			}
			if name == wantComm && isAgentLockHeldBy(state, pid) {
				return true, nil
			}
		}
	}
	return false, &processInventoryError{
		code:   proto.ErrorUninstallAgentProcessExeUnreadable,
		pid:    pid,
		detail: "exe: " + safeOSError(err),
		err:    err,
	}
}

func (u linuxUninstaller) canRuleOutRestrictedProcess(dir string, pid int, state, wantComm string) bool {
	if u.isExitedProcess(dir) {
		return true
	}
	name, stateCode, ok := u.readProcStatusIdentity(dir)
	if !ok {
		return false
	}
	if stateCode == 'Z' || stateCode == 'X' {
		return true
	}
	return name != "" && name != wantComm && !isAgentLockHeldBy(state, pid)
}

func (u linuxUninstaller) isProcessGone(procEntryDir string, err error) bool {
	if errors.Is(err, syscall.ESRCH) {
		return true
	}
	if !os.IsNotExist(err) {
		return false
	}
	if _, gone := os.Stat(procEntryDir); os.IsNotExist(gone) {
		return true
	}
	return u.isExitedProcess(procEntryDir)
}

func (u linuxUninstaller) isExitedProcess(procEntryDir string) bool {
	if stat, err := u.readProcFile(filepath.Join(procEntryDir, "stat")); err == nil {
		s := string(stat)
		if end := strings.LastIndexByte(s, ')'); end >= 0 && end+1 < len(s) {
			fields := strings.Fields(s[end+1:])
			if len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X") {
				return true
			}
		}
	}
	_, stateCode, ok := u.readProcStatusIdentity(procEntryDir)
	return ok && (stateCode == 'Z' || stateCode == 'X')
}

func (u linuxUninstaller) readProcStatusIdentity(procEntryDir string) (name string, state byte, ok bool) {
	raw, err := u.readProcFile(filepath.Join(procEntryDir, "status"))
	if err != nil {
		return "", 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, found := strings.CutPrefix(line, "Name:"); found {
			name = strings.TrimSpace(rest)
		} else if rest, found := strings.CutPrefix(line, "State:"); found {
			trimmed := strings.TrimSpace(rest)
			if len(trimmed) > 0 {
				state = trimmed[0]
			}
		}
	}
	return name, state, name != "" || state != 0
}

// expectedProcessComm is the Linux kernel TASK_COMM_LEN-1 (15 byte) name of
// binary as /proc/<pid>/status reports it under Name:.
func expectedProcessComm(binary string) string {
	base := filepath.Base(binary)
	if len(base) > 15 {
		return base[:15]
	}
	return base
}

// isAgentLockHeldBy reports whether <state>/agent.lock currently has an active
// exclusive flock held by another open file description and records pid. It
// opens the file read-only so dry-run never creates or mutates state.
func isAgentLockHeldBy(state string, pid int) bool {
	if pid <= 0 || state == "" {
		return false
	}
	path := filepath.Join(state, agentLockFile)
	if lockHolderPID(path) != pid {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false
	} else if !errors.Is(err, syscall.EWOULDBLOCK) {
		return false
	}
	return lockHolderPID(path) == pid
}

// safeOSError formats an OS/syscall error class without leaking file paths or
// process arguments into checklist output.
func safeOSError(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, os.ErrNotExist):
		return "not found"
	default:
		return "unreadable"
	}
}

func agentRunArgs(data []byte, binary, state string) bool {
	args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
	if len(args) < 2 || args[1] != "run" || !sameAgentBinary(args[0], binary) {
		return false
	}
	for i, arg := range args {
		if arg == "--state" && i+1 < len(args) && filepath.Clean(args[i+1]) == state {
			return true
		}
		if strings.HasPrefix(arg, "--state=") && filepath.Clean(strings.TrimPrefix(arg, "--state=")) == state {
			return true
		}
	}
	return false
}

func sameAgentBinary(a, b string) bool {
	resolve := func(path string) string {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return resolved
		}
		return filepath.Clean(path)
	}
	return resolve(a) == resolve(b)
}

func (u linuxUninstaller) waitStopped(ctx context.Context, state string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		pids, err := u.processes(state)
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("agent processes %v have not stopped: %w", pids, ctx.Err())
		case <-ticker.C:
		}
	}
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
