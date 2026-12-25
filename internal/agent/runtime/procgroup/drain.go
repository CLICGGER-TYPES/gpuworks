package procgroup

// A drain is the stop of a target that may hold accelerator resources: a
// SIGTERM, a SIGKILL once the graceful window has passed, and the exited
// descendants this process has adopted reaped as they appear. The Tracker
// stops its workloads through it (Stop), and callers with no pid file for a
// target use Drain or DrainProcess.

import (
	"context"
	"fmt"
	"syscall"
	"time"
)

// Drain stops the process group led by pgid the way Stop stops a tracked
// workload's, for a group this process has no pid file for: a launch whose
// record was never written or has already been forgotten.
func Drain(ctx context.Context, pgid int, grace, killWait time.Duration) error {
	return drainGroup(ctx, pgid, fmt.Sprintf("process group %d", pgid), grace, killWait, liveGroup)
}

// DrainProcess stops one process without signalling its process group, for a
// leftover that shares its group with processes this one must not signal. It
// reaps nothing: a member of a shared group cannot be told from a command
// this process is waiting for, and waiting for it would take the exit status
// that caller is owed.
func DrainProcess(ctx context.Context, pid int, grace, killWait time.Duration) error {
	return drain(ctx, drainTarget{
		what: fmt.Sprintf("process %d", pid),
		send: func(sig syscall.Signal) error {
			return liveSignaller.send(pid, sig)
		},
		present: func() bool { return Alive(pid) },
		working: func() bool { return processStillWorking(pid) },
	}, grace, killWait)
}

// groupProbe is how a drain observes a process group. Tests substitute
// fields, so a stop can be exercised on a group the test describes rather
// than one it has to produce.
type groupProbe struct {
	// stillWorking reports whether a group that answers signal 0 after
	// SIGKILL holds more than exited processes awaiting a wait(2).
	stillWorking func(pgid int) bool
	// reap waits for the group's exited members this process has been
	// handed, except its leader, and returns how many it reaped.
	reap func(pgid int) int
	// discover finds descendants of pgid that moved to another process group
	// (e.g. via setpgid or setsid) so Stop signals and waits for them too.
	discover func(pgid int) []procMember
	// memberStatus reports whether a discovered escaped member is still
	// present in the process table and whether it is still working (not just
	// an exited zombie awaiting wait).
	memberStatus func(m procMember) (present, working bool)
	// signalMember signals one escaped member (and its own process group when
	// safe) after verifying its kernel start time to guard against PID reuse.
	signalMember func(m procMember, rootPGID int, sig syscall.Signal) error
	// reapEscaped collects exited escaped descendants adopted by this process.
	reapEscaped func(escaped map[int]procMember) int
}

// procMember identifies a process by PID, process group, and kernel start time
// (clock ticks since boot) so PID reuse cannot cause a teardown to signal or
// wait for an unrelated process.
type procMember struct {
	pid   int
	pgid  int
	start uint64
}

// liveGroup observes the real process table.
var liveGroup = groupProbe{
	stillWorking: groupStillWorking,
	reap:         reapOrphans,
	discover:     discoverGroupEscaped,
	memberStatus: escapedMemberStatus,
	signalMember: signalEscapedMember,
	reapEscaped:  reapEscapedOrphans,
}

func drainGroup(ctx context.Context, pgid int, what string, grace, killWait time.Duration, probe groupProbe) error {
	escaped := map[int]procMember{}
	discover := func(sig syscall.Signal) error {
		if probe.discover == nil {
			return nil
		}
		var firstErr error
		for _, m := range probe.discover(pgid) {
			if prev, exists := escaped[m.pid]; exists && prev.start == m.start {
				continue
			}
			escaped[m.pid] = m
			if sig != 0 && probe.signalMember != nil {
				if err := probe.signalMember(m, pgid, sig); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		return firstErr
	}
	return drain(ctx, drainTarget{
		what: what,
		send: func(sig syscall.Signal) error {
			// Snapshot escaped descendants before signalling -pgid: once the
			// leader exits they are reparented to this subreaper and can no
			// longer be traced back to the leader by ppid or TracerPid.
			_ = discover(0)
			// send counts a group that is already gone as delivered, and signals
			// as the group's owner when the agent itself may not (see signaller).
			firstErr := liveSignaller.send(-pgid, sig)
			if probe.signalMember != nil {
				for _, m := range escaped {
					if err := probe.signalMember(m, pgid, sig); err != nil && firstErr == nil {
						firstErr = err
					}
				}
			}
			return firstErr
		},
		refresh: func(killed bool) {
			sig := syscall.SIGTERM
			if killed {
				sig = syscall.SIGKILL
			}
			_ = discover(sig)
		},
		present: func() bool {
			alive := groupAlive(pgid)
			if probe.memberStatus == nil {
				return alive
			}
			for pid, m := range escaped {
				present, _ := probe.memberStatus(m)
				if !present {
					delete(escaped, pid)
				}
			}
			return alive || len(escaped) > 0
		},
		working: func() bool {
			if groupAlive(pgid) && probe.stillWorking(pgid) {
				return true
			}
			if probe.memberStatus == nil {
				return false
			}
			for pid, m := range escaped {
				present, working := probe.memberStatus(m)
				if !present {
					delete(escaped, pid)
					continue
				}
				if working {
					return true
				}
			}
			return false
		},
		reap: func() int {
			n := 0
			if probe.reap != nil {
				n += probe.reap(pgid)
			}
			if probe.reapEscaped != nil && len(escaped) > 0 {
				n += probe.reapEscaped(escaped)
			}
			return n
		},
	}, grace, killWait)
}

// drainTarget is what one drain signals and waits for.
type drainTarget struct {
	// what names the target in an error.
	what string
	// send delivers sig to the target (and any discovered descendants).
	send func(sig syscall.Signal) error
	// refresh discovers newly escaped descendants during the wait loop.
	refresh func(killed bool)
	// present reports whether anything of the target is still there.
	present func() bool
	// working reports whether, after SIGKILL, it still holds resources.
	working func() bool
	// reap collects what of the target this process may wait for; nil when
	// none of it may be.
	reap func() int
}

func drain(ctx context.Context, target drainTarget, grace, killWait time.Duration) error {
	if err := target.send(syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop %s: %w", target.what, err)
	}
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	killed := false
	for {
		if target.refresh != nil {
			target.refresh(killed)
		}
		// Reaping first is what lets the target go away at all: an exited
		// process keeps answering signal 0 until someone waits for it.
		if target.reap != nil {
			target.reap()
		}
		if !target.present() {
			return nil
		}
		if killed && !target.working() {
			// What is left are exited processes, and one that exited after
			// the reap above is one nothing else will ever wait for.
			if target.reap != nil {
				target.reap()
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			if killed {
				return fmt.Errorf("%s is %w (kill wait %s)", target.what, ErrNotDrained, killWait)
			}
			if err := target.send(syscall.SIGKILL); err != nil {
				return fmt.Errorf("kill %s: %w", target.what, err)
			}
			killed = true
			deadline.Reset(killWait)
		case <-tick.C:
		}
	}
}
