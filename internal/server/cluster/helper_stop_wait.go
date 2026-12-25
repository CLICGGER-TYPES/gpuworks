package cluster

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// helperStopWaitBase is the helper's stop wait on the standard and the
// slow-storage tier.
const helperStopWaitBase = 15 * time.Second

// HelperStopWait is how long an interrupted database helper of a member on
// tier may take to close its raft directory before it is killed. Closing
// ends with the directory's last writes reaching the disk, which on slow
// storage takes several seconds; a helper killed over that is reported as a
// failed stop, and an install handing the member to its service then fails.
// So the wait follows the tier's storage: 15 seconds on standard and
// slow-storage, longer in proportion on a tier that runs slower
// (storagetier.Tier.Stretch).
//
// The helper is the last thing a stopping server closes. Its wait is one
// share of the whole server's stop bound, which is the member unit's
// TimeoutStopSec and how long the installer waits at the handover (30
// seconds on standard and slow-storage, app.MemberStopTimeout); the steps
// before it (requests draining, the member withdrawing) have the rest. A
// member that leads the database hands its leadership over just before this
// wait (handoverBound, the tier's longest election timer). A handover that
// succeeds takes milliseconds; only one that fails while the steps before
// it also used their whole share and the helper then needs its whole wait
// can take the stop past the unit's bound, and then systemd kills what is
// left, which the next start recovers like any kill. An install without a
// unit is a single member, which has nobody to hand over to and skips the
// step at once (docs/adr/0112-server-unit-kill-mode-mixed.md, decisions 4
// and 10).
func HelperStopWait(tier storagetier.Tier) time.Duration {
	return tier.Stretch(helperStopWaitBase)
}

// stopWait is HelperStopWait for the tier a node of this configuration runs
// with: its own, else the process's, else standard (storageTier). Every stop
// of a started node takes its wait from here, so the tier cannot fall back to
// standard on the way.
func (c DatabaseConfig) stopWait() time.Duration {
	return HelperStopWait(c.storageTier())
}
