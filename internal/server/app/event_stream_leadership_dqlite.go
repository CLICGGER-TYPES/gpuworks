//go:build linux && dqlite

package app

// watchLeaderEventStream returns the /api/v1/events leadership watch hook on a
// control-plane cluster member, or nil on a single server.
func (a *App) watchLeaderEventStream() func() (<-chan struct{}, bool) {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || !runtime.clusterMember() {
		return nil
	}
	return func() (<-chan struct{}, bool) {
		return a.eventStreams.watch(a.servesLeaderEventStream)
	}
}

func (r *memberRuntime) attachEventStreamLeadership(a *App) {
	if r == nil || r.forward == nil || a == nil {
		return
	}
	r.forward.onLeaderLost = a.eventStreams.notifyLost
	if a.hub != nil {
		r.forward.onBecameLeader = a.hub.NoteObservationStart
	}
	a.eventForward.Store(r.forward)
}

func (a *App) servesLeaderEventStream() bool {
	if a == nil {
		return true
	}
	f := a.eventForward.Load()
	if f == nil || !f.routed() {
		return true
	}
	if f.readinessNodeLost() {
		return false
	}
	leader, known := f.observedLeader()
	return known && leader == f.memberID()
}

func (f *memberForward) notifyLeaderLost() {
	if f == nil {
		return
	}
	f.leaderLost.Store(true)
	if f.onLeaderLost != nil {
		f.onLeaderLost()
	}
}

func (f *memberForward) notifyLeaderLostIfUnobserved() {
	if f == nil {
		return
	}
	if f.readinessNodeLost() {
		f.notifyLeaderLost()
		return
	}
	if _, known := f.observedLeader(); !known {
		f.notifyLeaderLost()
	}
}

func (f *memberForward) notifyBecameLeader() {
	if f != nil && f.onBecameLeader != nil {
		f.onBecameLeader()
	}
}

func (f *memberForward) onObservedLeaderRole(previous *memberLeaderObservation, leader, id uint64) int {
	if leader != id {
		f.notifyLeaderLost()
		if f.sessions != nil && f.drop != nil {
			if closed := f.sessions(); closed > 0 {
				f.drop()
				return closed
			}
		}
		return 0
	}
	regained := f.leaderLost.Swap(false)
	if previous == nil || previous.leader != id || regained {
		f.notifyBecameLeader()
	}
	return 0
}

func (a *App) stopLeaderEventStreams() {
	a.eventStreams.stop()
}
