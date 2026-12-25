package app

import (
	"context"
	"log/slog"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/engine"
)

// An instance's failed start is reported from the engine's goroutine, which
// does not wait for the background work to start: a desired state applied
// first (TestCollectorScrapesTheMetricsPortFromTheDesiredStateOnTheWire does
// exactly that) has instances failing while the runtime check is being set
// up. Looking at the check from there must not race with starting it.
//
//	go test -race -count=20 -run '^TestAFailedStartReportedWhileTheCardCheckStartsDoesNotRace$' ./internal/agent/app/
func TestAFailedStartReportedWhileTheCardCheckStartsDoesNotRace(t *testing.T) {
	n := newNodeRuntime(slog.New(slog.DiscardHandler), nil, t.TempDir(), "none", metricsOnlyProber{}, nil)
	n.cards.instanceCardIdents = func(string) ([]string, engine.HeldCards) { return nil, engine.HeldCards{} }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	reported := make(chan struct{})
	go func() {
		defer close(reported)
		n.cardWork().recheckCardsAfterStartFailure("failed-instance")
	}()
	n.cardWork().startCardSmoke(ctx)
	<-reported

	smoke := n.cards.smoke.Load()
	if smoke == nil {
		t.Fatal("the runtime check never started on a node with a host runtime check: the race was not exercised")
	}
	if smoke.ctx != ctx {
		t.Fatal("the runtime check was published without the lifetime it runs for")
	}
}
