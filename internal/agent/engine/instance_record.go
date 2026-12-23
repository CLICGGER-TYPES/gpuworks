package engine

import (
	"context"

	"gpuworks.ai/gpuworks/internal/proto"
)

// instanceRecord holds all active per-instance state for one UUID: its desired
// generation, serialized reconcile/teardown attempt, pending follow-up, cleanup
// obligation, engine process facts, serving epoch, and active HTTP health
// probe. When none of those remain (after removal and teardown complete), the
// record is pruned atomically from Engine.instances (ADR 0066).
type instanceRecord struct {
	hasDesired     bool
	desired        proto.InstanceDesiredState
	inFlight       bool
	inFlightCancel context.CancelFunc
	hasPending     bool
	pending        pendingEnsure
	hasCleanup     bool
	cleanup        proto.InstanceDesiredState
	process        *processFacts
	servingEpoch   uint64
	healthProbe    *healthProbeTask
	// logMask is derived from the launches received for the instance's current
	// container (log_mask.go). It does not keep the record alive: it goes
	// with it.
	logMask *LogMask
}

func (r *instanceRecord) empty() bool {
	return !r.hasDesired &&
		!r.inFlight &&
		r.inFlightCancel == nil &&
		!r.hasPending &&
		!r.hasCleanup &&
		r.process == nil &&
		r.servingEpoch == 0 &&
		r.healthProbe == nil
}

// instanceLocked returns uuid's record, creating it on first write. e.mu is held.
func (e *Engine) instanceLocked(uuid string) *instanceRecord {
	if e.instances == nil {
		e.instances = map[string]*instanceRecord{}
	}
	r := e.instances[uuid]
	if r == nil {
		r = &instanceRecord{}
		e.instances[uuid] = r
	}
	return r
}

// pruneInstanceLocked removes uuid's record once no active state remains. e.mu is held.
func (e *Engine) pruneInstanceLocked(uuid string) {
	if r := e.instances[uuid]; r != nil && r.empty() {
		delete(e.instances, uuid)
	}
}

// desiredLocked returns uuid's desired spec when present. e.mu is held.
func (e *Engine) desiredLocked(uuid string) (proto.InstanceDesiredState, bool) {
	if r := e.instances[uuid]; r != nil && r.hasDesired {
		return r.desired, true
	}
	return proto.InstanceDesiredState{}, false
}

// setDesiredLocked stores uuid's desired spec. e.mu is held.
func (e *Engine) setDesiredLocked(spec proto.InstanceDesiredState) {
	r := e.instanceLocked(spec.UUID)
	r.hasDesired = true
	r.desired = spec
	if r.logMask == nil {
		r.logMask = &LogMask{}
	}
	r.logMask.add(spec)
}

// clearDesiredLocked removes uuid's desired spec and prunes if empty. e.mu is held.
func (e *Engine) clearDesiredLocked(uuid string) {
	if r := e.instances[uuid]; r != nil {
		r.hasDesired = false
		r.desired = proto.InstanceDesiredState{}
		e.pruneInstanceLocked(uuid)
	}
}

// inFlightLocked reports whether uuid has an active reconcile or teardown. e.mu is held.
func (e *Engine) inFlightLocked(uuid string) bool {
	r := e.instances[uuid]
	return r != nil && r.inFlight
}

// servingEpochLocked returns uuid's serving epoch (0 when not watched). e.mu is held.
func (e *Engine) servingEpochLocked(uuid string) uint64 {
	if r := e.instances[uuid]; r != nil {
		return r.servingEpoch
	}
	return 0
}

// clearServingEpochLocked drops uuid's serving marker and prunes if empty. e.mu is held.
func (e *Engine) clearServingEpochLocked(uuid string) {
	if r := e.instances[uuid]; r != nil {
		r.servingEpoch = 0
		e.pruneInstanceLocked(uuid)
	}
}

// hasInFlightLocked reports whether any instance has a reconcile or teardown in flight. e.mu is held.
func (e *Engine) hasInFlightLocked() bool {
	for _, r := range e.instances {
		if r.inFlight {
			return true
		}
	}
	return false
}

// hasCleanupRequiredLocked reports whether any instance still awaits teardown. e.mu is held.
func (e *Engine) hasCleanupRequiredLocked() bool {
	for _, r := range e.instances {
		if r.hasCleanup {
			return true
		}
	}
	return false
}
