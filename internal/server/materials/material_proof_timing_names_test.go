//go:build linux && dqlite

package materials

import "gpuworks.ai/gpuworks/internal/server/cluster/storagetier"

// The standard tier's proof timing, under the names the worker's tests used
// while it was the only timing. A worker built by NewEligibility runs
// at it until setProofTiming says otherwise.
var (
	materialEligibilityWindow = ProofTimingFor(storagetier.Standard).window()
	materialUnconfirmedLimit  = ProofTimingFor(storagetier.Standard).unconfirmedLimit()
	materialIdleReproofRest   = ProofTimingFor(storagetier.Standard).cadence()
)
