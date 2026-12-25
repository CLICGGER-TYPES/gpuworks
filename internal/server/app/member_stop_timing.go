package app

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// The stop bounds of a cluster member follow its storage tier
// (docs/adr/0112-server-unit-kill-mode-mixed.md, decisions 4 and 10): a
// wait for work that depends on storage (commits, local writes, file
// hashes) is stretched with storagetier.Tier.Stretch, so the standard and
// the slow-storage tier keep the values below and a tier that runs slower
// gets them longer in proportion. A wait that depends on clients and the
// network is not.

// memberHTTPShutdownTimeout is how long a stopping member's public listener
// waits for its requests before it closes their connections. It depends on
// clients and the network, not on storage, so it does not follow the tier.
const memberHTTPShutdownTimeout = 5 * time.Second

// memberStopStepBound is what decision 4 gives each step of a member's stop
// that waits for storage: the business generation's wind-down after the
// listener's shutdown, the material confirmation's stop (an in-flight
// renewal's hashes and grant commit) and each access listener's close (the
// peers' material requests it admitted). memberStopStep is it on a tier.
const memberStopStepBound = 5 * time.Second

func memberStopStep(tier storagetier.Tier) time.Duration {
	return tier.Stretch(memberStopStepBound)
}

// memberBusinessStopTimeoutFor bounds the business generation's stop when a
// member on tier stops. The stop starts together with the listener's
// shutdown, and a request still running then ends only when the listener
// closes its connection, so the bound covers that shutdown and then the
// generation's wind-down. A stop that still cannot finish within it makes Run
// return an error; the service then ends failed, which is reported, not
// hidden (ADR 0112, decision 4).
func memberBusinessStopTimeoutFor(tier storagetier.Tier) time.Duration {
	return memberHTTPShutdownTimeout + memberStopStep(tier)
}

// MemberStopTimeout is the whole stop bound of a cluster member's server on
// tier: its service unit's TimeoutStopSec, and how long the installer waits
// for a member's server to exit when it hands the member to its service. It
// is 30 seconds on the standard and the slow-storage tier.
//
// It is a share-out, not the sum of the steps' bounds: the outer HTTP
// shutdown and the business generation's wind-down, one more step bound for
// the other steps before the helper (they are cancelled when the stop begins
// and wind down beside the business generation), and the helper's own wait,
// rounded up to whole seconds. A stop whose steps each use their whole bound
// one after another runs past it and ends as systemd's timeout (ADR 0112,
// decision 4, path E).
func MemberStopTimeout(tier storagetier.Tier) time.Duration {
	whole := memberBusinessStopTimeoutFor(tier) + memberStopStep(tier) + cluster.HelperStopWait(tier)
	return (whole + time.Second - 1).Truncate(time.Second)
}
