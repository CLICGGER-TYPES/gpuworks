package agentupgrade

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestUpgradeErrorsClearedOnPolledSuccessAndIsolated(t *testing.T) {
	f := newFixture(t, 1, true)
	f.create(t, "k-poll", []string{"n1"}, 0)
	f.tick(t)

	// Record a valid failure from the active baseline session.
	f.s.Observe(Observation{
		NodeUUID:  "n1",
		SessionID: "old-n1",
		Version:   "old",
		State:     "failed",
		Error:     "install refused",
		At:        f.now,
	})
	f.tick(t)

	errs := f.s.UpgradeErrors()
	if errs["n1"] != "install refused" {
		t.Fatalf("UpgradeErrors = %v, want n1=install refused", errs)
	}
	// Mutating the returned copy must not affect internal state.
	errs["n1"] = "tampered"
	if f.s.UpgradeErrors()["n1"] != "install refused" {
		t.Fatalf("UpgradeErrors returned aliased map")
	}

	// Start a second upgrade attempt and simulate the agent reconnecting on the
	// target version, discovered via polling (observeConnection) rather than an
	// observation event.
	f.create(t, "k-poll-2", []string{"n1"}, 0)
	f.tick(t)
	// Seed a stale error to verify observeConnection explicitly clears it.
	f.s.setUpgradeError("n1", "stale failure")
	f.tr.set("n1", Connection{SessionID: "new-n1", Version: "target", Ready: true, Caps: []string{proto.CapUpgradePush}})
	f.tick(t)

	if got := f.s.UpgradeErrors()["n1"]; got != "" {
		t.Fatalf("polled success did not clear upgrade error: %q", got)
	}
}

func TestUpgradeErrorsIgnoresSupersededSessionLateFailure(t *testing.T) {
	f := newFixture(t, 1, true)
	f.create(t, "k-late", []string{"n1"}, 0)
	f.tick(t)

	// The node completes the upgrade on a new formal session at the target version.
	f.tr.set("n1", Connection{SessionID: "new-n1", Version: "target", Ready: true, Caps: []string{proto.CapUpgradePush}})
	f.tick(t)

	// A delayed failure from the superseded session must NOT create a ghost error.
	f.s.Observe(Observation{
		NodeUUID:  "n1",
		SessionID: "old-n1",
		Version:   "old",
		State:     "failed",
		Error:     "stale superseded failure",
		At:        f.now,
	})
	f.tick(t)

	if errs := f.s.UpgradeErrors(); len(errs) != 0 {
		t.Fatalf("superseded-session failure created ghost error: %v", errs)
	}
}

func TestUpgradeErrorsPrunesRemovedNodes(t *testing.T) {
	f := newFixture(t, 1, true)
	f.create(t, "k-remove", []string{"n1"}, 0)
	f.tick(t)

	// Fail the upgrade so latestErrors holds an entry for n1.
	f.s.Observe(Observation{
		NodeUUID:  "n1",
		SessionID: "old-n1",
		Version:   "old",
		State:     "failed",
		Error:     "install refused",
		At:        f.now,
	})
	f.tick(t)
	if f.s.UpgradeErrors()["n1"] != "install refused" {
		t.Fatalf("expected error before deletion, got %v", f.s.UpgradeErrors())
	}

	// Delete the node from the store; the next reconcile pass must prune n1.
	if err := f.st.DeleteNode("n1"); err != nil {
		t.Fatal(err)
	}
	f.tick(t)

	if errs := f.s.UpgradeErrors(); len(errs) != 0 {
		t.Fatalf("removed node leaked in UpgradeErrors: %v", errs)
	}
}
