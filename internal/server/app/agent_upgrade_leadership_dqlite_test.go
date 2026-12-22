//go:build linux && dqlite

package app

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The Agent upgrade loop follows the scheduling leader the controller's
// supervision observes (ADR 0090 decision 10): it does not run while this
// member is not the leader, it starts — recovering first — when the member
// becomes leader, and it exits when the role is lost, so the next time the
// member leads it starts, and recovers, again. A Service built beside the
// leader's upgrades, as a member's business re-activation builds one,
// rewrites none of them.
func TestAgentUpgradeRunFollowsTheSchedulingLeader(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "upgrades.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := agentupgrade.Config{TargetVersion: "target", ArtifactDir: t.TempDir(), Transport: upgradeAdapterTransport{}, Gateway: upgradeAdapterGateway{}, ReadBinary: func(string) ([]byte, error) { return []byte("verified-fixture"), nil }, PollInterval: time.Millisecond}
	svc, err := agentupgrade.New(st.AgentUpgradeRepo(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run, err := st.CreateAgentUpgrade(&store.AgentUpgradeRun{IdempotencyKey: "mid-batch", RequestFingerprint: "mid-batch", TargetVersion: "target"}, []store.AgentUpgradeItem{{NodeUUID: "n1", Phase: "queued"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.AgentUpgradeItem(run.ID, "n1")
	if err != nil {
		t.Fatal(err)
	}
	transferring := func(from string) {
		t.Helper()
		if ok, err := st.UpdateAgentUpgradeItem(item.ID, []string{from}, map[string]any{"phase": "transferring", "baseline_session_id": "s1", "started_at": now, "deadline_at": now.Add(time.Hour)}); err != nil || !ok {
			t.Fatalf("set transferring from %s = %v, %v", from, ok, err)
		}
	}
	phase := func() string {
		t.Helper()
		i, err := st.AgentUpgradeItem(run.ID, "n1")
		if err != nil {
			t.Fatal(err)
		}
		return i.Phase
	}
	await := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for phase() != want {
			if time.Now().After(deadline) {
				t.Fatalf("upgrade = %s; want %s", phase(), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	transferring("queued")

	// A member's business re-activation builds a Service: nothing changes.
	before, _ := st.AgentUpgradeItems(run.ID)
	if _, err := agentupgrade.New(st.AgentUpgradeRepo(), cfg); err != nil {
		t.Fatal(err)
	}
	after, _ := st.AgentUpgradeItems(run.ID)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a re-activation rewrote upgrades:\nbefore %+v\nafter  %+v", before, after)
	}

	var leader atomic.Bool
	observe := func(context.Context) (bool, error) { return leader.Load(), nil }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseControllerFrom(ctx, false, observe, func(ctx context.Context) {
			svc.RunBeside(ctx, func(ctx context.Context) { <-ctx.Done() })
		}, log, time.Millisecond, time.Second, nil, nil, nil)
	}()
	t.Cleanup(func() { cancel(); <-done })

	time.Sleep(200 * time.Millisecond)
	if got := phase(); got != "transferring" {
		t.Fatalf("a member that is not the leader changed the upgrade to %s", got)
	}
	leader.Store(true)
	await("observing_recovery")
	leader.Store(false)
	time.Sleep(200 * time.Millisecond)
	transferring("observing_recovery")
	time.Sleep(200 * time.Millisecond)
	if got := phase(); got != "transferring" {
		t.Fatalf("the loop still ran after the role was lost: upgrade = %s", got)
	}
	// Leading again starts a new Run, which recovers again: the earlier one
	// had exited.
	leader.Store(true)
	await("observing_recovery")
}
