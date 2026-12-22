//go:build linux && dqlite

package materials

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// ActivelyReproofing reports a live background proof loop whose next
// successful proof can reopen the current closure.
func (e *Eligibility) ActivelyReproofing() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running && !e.stopped && e.runCtx != nil && e.runCtx.Err() == nil && e.onInvalidated != nil &&
		!e.provedAt.IsZero() && e.now().Before(e.provedAt.Add(e.timing.window()))
}

// Readiness is the readiness rule on the current result: eligible, and with
// at least the tier's margin of lifetime left.
func (e *Eligibility) Readiness() (bool, string, time.Duration) {
	if e == nil {
		return false, "proof_missing", 0
	}
	return e.eligibleForResult(e.ReadinessMargin())
}

// ReadinessMargin is the margin readiness requires; zero without a worker.
func (e *Eligibility) ReadinessMargin() time.Duration {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.timing.margin()
}

// ProofWindow is the lifetime of one proof at the worker's timing.
func (e *Eligibility) ProofWindow() time.Duration {
	if e == nil {
		return ProofTimingFor(storagetier.Standard).window()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.timing.window()
}

// SupersededBy is the refusal of a member whose data a restore superseded,
// nil when the last proof did not end on it.
func (e *Eligibility) SupersededBy() *clustergeneration.SupersededError {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refusal != materialmodel.RefusalDataSuperseded {
		return nil
	}
	return e.superseded
}
