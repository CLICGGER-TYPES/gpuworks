package app

import (
	"context"
	"log/slog"
	"time"

	"gpuworks.ai/gpuworks/internal/server/deployment"
)

// databaseStepStore is what the data rewrites a database gets once read and
// write: *store.Store, or the leader's term view of it.
type databaseStepStore interface {
	deployment.PrioritySchedulingStore
	CarryOverNetworkProxies() error
}

// databaseStep is one data rewrite a database gets once (ADR 0151 decision
// 5). Each keeps its own record of being done, so running it again on a
// database that has it changes nothing.
type databaseStep struct {
	name string
	run  func(st databaseStepStore, log *slog.Logger) error
}

// databaseSteps are the once-per-database rewrites the leader runs as its
// term begins. The data each leaves is read by the build before it too, so
// they run whatever builds the members run.
var databaseSteps = []databaseStep{
	{name: "priority_scheduling", run: turnOffUnrunPriorityScheduling},
	{name: "network_proxies", run: func(st databaseStepStore, _ *slog.Logger) error { return st.CarryOverNetworkProxies() }},
}

// turnOffUnrunPriorityScheduling runs the one-time priority scheduling step
// (deployment.TurnOffUnrunPriorityScheduling) and logs what it did. A row
// that cannot be read is logged and left as stored.
func turnOffUnrunPriorityScheduling(st databaseStepStore, log *slog.Logger) error {
	off, skipped, err := deployment.TurnOffUnrunPriorityScheduling(st)
	if err != nil {
		return err
	}
	if off > 0 {
		log.Info("stored priority scheduling off where the launch leaves it out", "deployments", off)
	}
	for id, cause := range skipped {
		log.Warn("priority scheduling of a deployment left as stored: it cannot be read", "deployment", id, "error", cause)
	}
	return nil
}

// runDatabaseSteps runs the database's once-only rewrites for one leadership
// term, in order, and returns once each has succeeded or the term ends. A
// step that fails (the database is often busy right after a leader change)
// is tried again within the term, from 2 s doubling up to an hour, so one
// that keeps failing is logged once an hour; a term that ends first leaves
// it to the next.
func runDatabaseSteps(ctx context.Context, st databaseStepStore, steps []databaseStep, log *slog.Logger) {
	for _, step := range steps {
		for wait := 2 * time.Second; ; wait = min(2*wait, time.Hour) {
			err := step.run(st, log)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return
			}
			log.Warn("a data step of the database failed; retried", "step", step.name, "err", err, "in", wait)
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}
}
