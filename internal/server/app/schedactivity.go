package app

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/schedactivity"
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
func (o *opsStats) newSchedulingActivity() {
	o.sched = &schedactivity.Service{
		Tracker: schedactivity.NewTracker(), Store: o.store, WriteStore: o.term, Retention: o.Retention,
		Now: func() time.Time { return o.now() },
	}
	o.store.SetEventObserver(o.sched.Tracker.Observe)
}

// replayScheduling resets and fills the activity's memory from the
// replicated event log at the start of a leadership term.
func (o *opsStats) replayScheduling(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	started := time.Now()
	read, dropped, err := o.sched.ReplayContext(ctx, o.now())
	if err != nil {
		if ctx.Err() == nil {
			o.log.Warn("scheduling activity replay failed; it counts from now on", "err", err, "events", read)
		}
		return
	}
	o.log.Info("scheduling activity replayed", "events", read, "dropped_while_replaying", dropped, "took", time.Since(started).Round(time.Millisecond))
}

// recomputeSchedulingHistory runs the one-off day-by-day recomputation of
// retained historical scheduling hours after upgrading from local stats.db.
func (o *opsStats) recomputeSchedulingHistory(ctx context.Context) {
	if o.sched == nil || ctx.Err() != nil {
		return
	}
	if err := o.sched.RecomputeHistory(ctx, o.location()); err != nil && ctx.Err() == nil {
		o.log.Warn("scheduling activity historical recomputation failed; the next term will retry", "err", err)
	}
}

// flushScheduling writes the activity's finished hours (and, final, the one
// in progress) to the replicated database.
func (o *opsStats) flushScheduling(ctx context.Context, final bool) {
	if o.sched == nil {
		return
	}
	if err := o.sched.Flush(ctx, final); err != nil && ctx.Err() == nil {
		o.log.Warn("scheduling activity flush failed; it is written with the next flush", "err", err)
	}
}
