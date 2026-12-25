package app

import (
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/schedactivity"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The scheduling activity (internal/server/schedactivity) is counted beside
// the other long-term statistics: the store hands it every scheduling and
// residency event once written, the leader replays the last 24 hours from
// the replicated event log at the start of every leadership term (clamped to
// the event retention cutoff), and writes every finished hour whole to the
// replicated database (ADR 0120 decision 4.4).

// newSchedulingActivity makes the activity and hooks it to the store's event
// writes before anything is written, so the replay and the events observed
// meanwhile leave nothing out.
func newSchedulingActivity(st, term *store.Store, ops *opsstats.Service) *schedactivity.Service {
	svc := &schedactivity.Service{
		Tracker:    schedactivity.NewTracker(),
		Store:      st.SchedActivityRepo(),
		WriteStore: term.SchedActivityRepo(),
		Retention:  func() schedactivity.Retention { return store.SchedActivityRetention(ops.Retention()) },
		Now:        ops.Now,
	}
	st.SetEventObserver(svc.Tracker.Observe)
	return svc
}
