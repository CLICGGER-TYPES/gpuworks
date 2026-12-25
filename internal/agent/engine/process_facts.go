package engine

// processFacts is what the agent learned about one instance's engine process,
// true only while that process lives. A container started later under the
// same UUID is a new process and knows none of it. The record is bounded by
// its process: it starts empty where a container is created (startOrAdopt,
// which also covers a dead container replaced without passing through
// reclaimInstance) and goes whole where a container is confirmed gone
// (reclaimInstance) and on a runtime switch; no exit path removes a part of
// it (ADR 0066).
type processFacts struct {
	// sleepLevel is the level the engine sleeps at; sleepKnown is false until
	// this agent has learned it (adoptSleepLevel asks an engine it does not
	// remember). sleepGen is the InstanceDesiredState.SleepGen this agent last
	// applied or confirmed on the engine.
	sleepLevel int
	sleepKnown bool
	sleepGen   uint64
	// prewarmed: the cold sleep/wake prewarm is done, or not wanted (an
	// adopted engine whose API server was up at adoption may have served;
	// one still loading is prewarmed when it turns healthy).
	prewarmed bool
	// l1HostHeld: the engine completed an L1 sleep since its container
	// started, so it keeps that pinned host memory (holdsL1HostBuffer).
	l1HostHeld bool
	// sleepPIDs is, by card identity, the process the sleeping engine keeps
	// on each of its cards, learned when its residue was measured.
	sleepPIDs map[string]int
	// containerID is the immutable ID of the process's container, as its
	// runtime observation reported it to the server. A terminal report of
	// the process names it, so the server can tell it from a later attempt
	// the same instance started meanwhile (ADR 0110 decision 9).
	containerID string
	// imageID identifies the image of this same process, including after
	// an operator has retagged a known defective runner.
	imageID string
}

// processLocked is uuid's process record, made on first write. e.mu is held.
func (e *Engine) processLocked(uuid string) *processFacts {
	r := e.instanceLocked(uuid)
	if r.process == nil {
		r.process = &processFacts{}
	}
	return r.process
}

// processOfLocked is a copy of uuid's process record, the zero record when
// the agent knows nothing of the process. e.mu is held.
func (e *Engine) processOfLocked(uuid string) processFacts {
	if r := e.instances[uuid]; r != nil && r.process != nil {
		return *r.process
	}
	return processFacts{}
}

// setSleepLevelLocked records the level uuid's engine sleeps at. e.mu is held.
func (e *Engine) setSleepLevelLocked(uuid string, level int) {
	p := e.processLocked(uuid)
	p.sleepLevel, p.sleepKnown = level, true
}

// forgetProcess drops everything the agent knew about uuid's engine process,
// once its container is confirmed gone.
func (e *Engine) forgetProcess(uuid string) {
	e.mu.Lock()
	if r := e.instances[uuid]; r != nil {
		r.process = nil
		e.pruneInstanceLocked(uuid)
	}
	e.mu.Unlock()
}

// endedContainerID is the container a terminal report of uuid's process
// names: the one its observation reported, empty when none was reported. It
// is read before reclaimInstance forgets the process.
func (e *Engine) endedContainerID(uuid string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.processOfLocked(uuid).containerID
}
