//go:build linux

package procgroup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
)

func groupStillWorking(pgid int) bool {
	return groupHasLiveMembers("/proc", pgid) || !procShowsAllPIDs()
}

// groupHasLiveMembers checks a group that signal 0 still finds after SIGKILL.
// Only a visible group with every member confirmed exited can be drained.
func groupHasLiveMembers(procDir string, pgid int) bool {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return true
	}
	found := false
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		stat, err := readProcStat(procDir, entry.Name())
		if errors.Is(err, errProcessGone) {
			continue
		}
		if err != nil {
			return true
		}
		if stat.pgid != pgid {
			continue
		}

		found = true
		// An exited leader can still have other threads holding resources.
		if (stat.state != 'Z' && stat.state != 'X') || stat.threads != 1 {
			return true
		}
	}
	return !found
}

// processStillWorking reports whether one process is more than an exited one
// waiting to be reaped. A process this one did not start cannot be reaped by
// it, so its zombie must not keep a teardown pending.
func processStillWorking(pid int) bool {
	stat, err := readProcStat("/proc", strconv.Itoa(pid))
	if err != nil {
		// Gone, or nothing readable about it: either way there is nothing
		// left for this process to wait for.
		return false
	}
	return stat.state != 'Z' && stat.state != 'X'
}

// procStat is what this package reads out of /proc/<pid>/stat.
type procStat struct {
	state   byte
	ppid    int
	pgid    int
	sid     int
	threads int
	start   uint64
}

var (
	// errProcessGone says the pid has left the process table.
	errProcessGone = errors.New("process is gone")
	// errProcessUnreadable says the pid is there but nothing about it can be
	// concluded. A caller must never read it as "exited".
	errProcessUnreadable = errors.New("process status is unreadable")
)

func readProcStat(procDir, pid string) (procStat, error) {
	raw, err := os.ReadFile(filepath.Join(procDir, pid, "stat"))
	if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) {
		return procStat{}, errProcessGone
	}
	if err != nil {
		return procStat{}, err
	}

	// comm is parenthesized and can itself contain spaces and parentheses.
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 {
		return procStat{}, errProcessUnreadable
	}
	fields := bytes.Fields(raw[end+1:])
	// The tail starts with state (field 3), PPID, PGID, SID, ..., num_threads
	// (field 20), ..., starttime (field 22). A transient PGID of -1 is unknown.
	if len(fields) < 20 || len(fields[0]) != 1 {
		return procStat{}, errProcessUnreadable
	}
	ppid, ppidErr := strconv.Atoi(string(fields[1]))
	group, groupErr := strconv.Atoi(string(fields[2]))
	sid, sidErr := strconv.Atoi(string(fields[3]))
	threads, threadsErr := strconv.Atoi(string(fields[17]))
	start, startErr := strconv.ParseUint(string(fields[19]), 10, 64)
	if ppidErr != nil || groupErr != nil || sidErr != nil || threadsErr != nil || startErr != nil || group < 0 {
		return procStat{}, errProcessUnreadable
	}
	return procStat{state: fields[0][0], ppid: ppid, pgid: group, sid: sid, threads: threads, start: start}, nil
}

func readProcTracerPID(procDir, pid string) int {
	raw, err := os.ReadFile(filepath.Join(procDir, pid, "status"))
	if err != nil {
		return 0
	}
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		rest, ok := bytes.CutPrefix(line, []byte("TracerPid:"))
		if !ok {
			continue
		}
		tracer, err := strconv.Atoi(string(bytes.TrimSpace(rest)))
		if err != nil || tracer <= 0 {
			return 0
		}
		return tracer
	}
	return 0
}

func discoverGroupEscaped(pgid int) []procMember {
	return escapedGroupMembers("/proc", pgid, os.Getpid())
}

// escapedGroupMembers finds descendants (and PRoot tracees) of rootPGID that
// have moved into a different process group (via setpgid or setsid), so a stop
// that only signals -rootPGID cannot leave them running on the GPU after the
// leader exits.
func escapedGroupMembers(procDir string, rootPGID, selfPID int) []procMember {
	if rootPGID <= 1 {
		return nil
	}
	selfStat, selfErr := readProcStat(procDir, strconv.Itoa(selfPID))
	if selfErr != nil {
		// Fail closed without self identity: we cannot safely distinguish the
		// agent's own process group/session from escaped workload sessions.
		return nil
	}
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil
	}
	stats := make(map[int]procStat, len(entries))
	tracers := make(map[int]int)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		stat, err := readProcStat(procDir, entry.Name())
		if err != nil {
			continue
		}
		stats[pid] = stat
		if tracer := readProcTracerPID(procDir, entry.Name()); tracer > 1 {
			tracers[pid] = tracer
		}
	}

	inTree := make(map[int]bool)
	// Workloads launched with Setpgid (rather than Setsid) inherit an ancestor
	// session shared with unrelated sibling workloads. Record those inherited
	// sessions so session expansion only follows sessions created by the
	// workload or its escaped descendants.
	inheritedSessions := make(map[int]bool)
	for pid, st := range stats {
		if pid == rootPGID || st.pgid == rootPGID {
			inTree[pid] = true
			if st.sid != rootPGID {
				inheritedSessions[st.sid] = true
			}
		} else if st.sid == rootPGID {
			inTree[pid] = true
		}
	}
	if len(inTree) == 0 {
		return nil
	}
	escapedGroups := make(map[int]bool)
	escapedSessions := make(map[int]bool)
	for changed := true; changed; {
		changed = false
		for pid := range inTree {
			st := stats[pid]
			if st.pgid > 1 && st.pgid != rootPGID && st.pgid != selfStat.pgid {
				escapedGroups[st.pgid] = true
			}
			if st.sid > 1 && st.sid != rootPGID && st.sid != selfStat.sid && !inheritedSessions[st.sid] {
				escapedSessions[st.sid] = true
			}
		}
		for pid, st := range stats {
			if inTree[pid] {
				continue
			}
			if inTree[st.ppid] || inTree[tracers[pid]] || escapedGroups[st.pgid] || escapedSessions[st.sid] {
				inTree[pid] = true
				changed = true
			}
		}
	}
	var out []procMember
	for pid := range inTree {
		st := stats[pid]
		if st.pgid == rootPGID {
			continue
		}
		out = append(out, procMember{pid: pid, pgid: st.pgid, start: st.start})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

func escapedMemberStatus(m procMember) (present, working bool) {
	return memberState("/proc", m)
}

func memberState(procDir string, m procMember) (present, working bool) {
	stat, err := readProcStat(procDir, strconv.Itoa(m.pid))
	if errors.Is(err, errProcessGone) {
		return false, false
	}
	if err != nil {
		return true, true
	}
	if stat.start != m.start {
		return false, false
	}
	return true, (stat.state != 'Z' && stat.state != 'X') || stat.threads != 1
}

func signalEscapedMember(m procMember, rootPGID int, sig syscall.Signal) error {
	if m.pid <= 1 || m.pid == os.Getpid() {
		return nil
	}
	stat, err := readProcStat("/proc", strconv.Itoa(m.pid))
	if errors.Is(err, errProcessGone) {
		return nil
	}
	if err != nil {
		return err
	}
	if stat.start != m.start {
		return nil
	}
	var firstErr error
	if err := syscall.Kill(m.pid, sig); err != nil && err != syscall.ESRCH {
		firstErr = err
	}
	ownPGID, ownErr := syscall.Getpgid(0)
	if stat.pgid > 1 && stat.pgid != rootPGID && ownErr == nil && stat.pgid != ownPGID {
		if err := syscall.Kill(-stat.pgid, sig); err != nil && err != syscall.ESRCH && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// A hidepid mount can omit members rather than returning permission errors.
// A procfs from a different PID namespace also cannot prove the group empty.
func procShowsAllPIDs() bool {
	self, err := os.Readlink("/proc/self")
	if err != nil || self != strconv.Itoa(os.Getpid()) {
		return false
	}
	mounts, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return false
	}
	found := false
	for line := range bytes.SplitSeq(mounts, []byte("\n")) {
		fields := bytes.Fields(line)
		if len(fields) < 4 || !bytes.Equal(fields[1], []byte("/proc")) {
			continue
		}
		if !bytes.Equal(fields[2], []byte("proc")) || bytes.Contains(fields[3], []byte("hidepid=")) {
			return false
		}
		found = true
	}
	return found
}
