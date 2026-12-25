package app

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/controller"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

type stubDrainProbe struct{}

func (stubDrainProbe) InFlight(string) int { return 0 }

func TestClusterDrainProbeWrapsOnlyClusterMembers(t *testing.T) {
	base := stubDrainProbe{}
	if got := clusterDrainProbe(base, nil); got != base {
		t.Fatalf("single server (nil ha) wrapped drain probe: %T", got)
	}
	if got := clusterDrainProbe(base, &recordingRuntime{member: false}); got != base {
		t.Fatalf("non-member runtime wrapped drain probe: %T", got)
	}
	got := clusterDrainProbe(base, &recordingRuntime{member: true})
	if got == base {
		t.Fatal("cluster member did not wrap drain probe with term idle window")
	}
	// Verify it carries the default term drain idle window.
	tp, ok := got.(interface{ InFlight(string) int })
	if !ok || tp.InFlight("inst") != 0 {
		t.Fatalf("wrapped drain probe broken: %T", got)
	}
	want := controller.WithTermDrainIdleWindow(base, controller.DefaultTermDrainIdleWindow)
	if got != want {
		t.Fatalf("clusterDrainProbe = %#v, want %#v", got, want)
	}
}

func TestNewAgentUpgradesSetsTermIdleWindowOnlyOnClusterMembers(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := hub.New(st, nil)
	dir := t.TempDir()

	single, err := newAgentUpgrades(st, st, h, upgradeAdapterGateway{}, dir, agentbin.Files{}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	clusterSvc, err := newAgentUpgrades(st, st, h, upgradeAdapterGateway{}, dir, agentbin.Files{}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := single.TermIdleWindow(); got != 0 {
		t.Fatalf("single-server TermIdleWindow() = %v, want 0", got)
	}
	if got := clusterSvc.TermIdleWindow(); got != agentupgrade.DefaultDrainTimeout {
		t.Fatalf("cluster-member TermIdleWindow() = %v, want %v", got, agentupgrade.DefaultDrainTimeout)
	}
	if controller.DefaultTermDrainIdleWindow != 60*time.Second {
		t.Fatalf("DefaultTermDrainIdleWindow = %v, want 60s", controller.DefaultTermDrainIdleWindow)
	}
}
