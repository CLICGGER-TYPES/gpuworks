//go:build linux && dqlite

package app

import (
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
)

// memberLeaderObservations is the member's leader observation as the hub's
// offline writes read it (ADR 0110 decision 12.6): an offline write waits
// for an observation started after its deadline, and is written only when
// that observation names this member.
type memberLeaderObservations struct{ f *memberForward }

func (o memberLeaderObservations) Started() uint64 { return o.f.attempts.Load() }

func (o memberLeaderObservations) Latest() (uint64, bool) {
	obs := o.f.observed.Load()
	if obs == nil {
		return 0, false
	}
	return obs.seq, obs.leader == o.f.memberID()
}

// memberReconnectGrace is the hub's reconnect grace on this member: a direct
// agent session whose connection ended is written offline only when the
// agent has not registered again through another member within it (ADR 0110
// decision 12). It is given only to a member that serves the member route
// (routesMemberSessions): the route's server runs the leader observation the
// grace waits for (GWKS-981). local reads this member's own database node's
// leadership purely from memory so pending records are dropped when this
// member loses leadership (GWKS-1012).
func memberReconnectGrace(f *memberForward, local func() cluster.LocalLeadership) hub.ReconnectGraceConfig {
	tier := cluster.ProcessStorageTier()
	cfg := hub.ReconnectGraceConfig{
		Grace:        hub.ReconnectGrace(tier.Stretch),
		Observations: memberLeaderObservations{f: f},
	}
	if local != nil {
		cfg.LocalLeadership = func() (bool, bool, uint64) {
			s := local()
			return s.Known, s.Leading, s.LossSeq
		}
	}
	return cfg
}
