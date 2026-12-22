package procgroup

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// signaller delivers the signals a drain sends. kill(2) refuses with EPERM
// when the sender is not allowed to signal a target, and the sender here is
// the agent: root in the usual deployment, but root without CAP_KILL in a
// Kubernetes pod whose capability bounding set leaves it out. The unprivileged
// run user a root agent starts its workloads as (udocker) is then out of
// reach, and every stop of such a workload failed forever with EPERM while the
// workload kept its accelerator. CAP_SETUID is still there in that pod, so the
// signal is sent again as the uid that owns the target, which kill(2) always
// permits.
//
// The parts are fields so tests can describe a process table and a
// refusal instead of producing them.
type signaller struct {
	// kill is kill(2) as the agent itself.
	kill func(target int, sig syscall.Signal) error
	// owners reads who owns what kill(2) would signal: target > 0 is one
	// process, target < 0 the group -target. uids are the real uids of its
	// members that have not exited; sawMember says whether it had any member
	// at all, exited ones included. An error means nothing can be concluded.
	owners func(target int) (uids []int, sawMember bool, err error)
	// killAs is kill(2) sent as the given uid.
	killAs func(uid, target int, sig syscall.Signal) error
	// euid is the uid the agent signals as without help.
	euid func() int
}

// liveSignaller sends real signals.
var liveSignaller = signaller{
	kill:   func(target int, sig syscall.Signal) error { return syscall.Kill(target, sig) },
	owners: liveOwners,
	killAs: killAsUID,
	euid:   os.Geteuid,
}

// send delivers sig to target. A target that is already gone is a success: the
// signal's purpose is served. A refusal (EPERM) is retried as the owner of the
// target only when the target is owned by a uid other than the agent's own, and
// only as exactly that uid; a refusal for a target the agent already owns has
// nothing to escalate to, and is returned as it came.
//
// Signalling as the owner can only reach that owner's processes, so a pid that
// is recycled between the read of its owner and the signal cannot cause a
// process of another uid to be signalled.
func (s signaller) send(target int, sig syscall.Signal) error {
	err := s.kill(target, sig)
	switch {
	case err == nil || errors.Is(err, syscall.ESRCH):
		return nil
	case !errors.Is(err, syscall.EPERM):
		return err
	}
	uids, sawMember, ownErr := s.owners(target)
	if ownErr != nil {
		return fmt.Errorf("%w (and who owns it cannot be read: %v)", err, ownErr)
	}
	if sawMember && len(uids) == 0 {
		// Only exited processes remain; kill(2) still checks permission for
		// those, but there is nothing left to stop.
		return nil
	}
	self := s.euid()
	var foreign []int
	for _, uid := range uids {
		if uid != self {
			foreign = append(foreign, uid)
		}
	}
	if len(foreign) == 0 {
		return err
	}
	for _, uid := range foreign {
		if asErr := s.killAs(uid, target, sig); asErr != nil && !errors.Is(asErr, syscall.ESRCH) {
			return fmt.Errorf("%w; signalling it as its owner uid %d failed: %w", err, uid, asErr)
		}
	}
	return nil
}
