//go:build linux && dqlite

package app

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/bus"
)

// A business generation assembled the way prepareClosedBusiness assembles it
// reads the closed member's material service pointers: the closed App's
// constructor lends them and assembleBusinessGeneration hands them on. A
// generation that kept or adopted its own would hold copies in, and answer
// healthz from, a service the closed member has since stopped (ADR 0109
// decision 10, amendment of 2026-12-12; ADR 0066).
func TestAssembledBusinessGenerationReadsTheClosedMembersMaterialPointers(t *testing.T) {
	bundle, st, signer, dataDir := newEnrollmentFixture(t)
	bundle.master = "generation-material-master-secret"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	owner, err := prepareEnrollmentServer(bundle, st, signer, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := normalizeRuntimeConfig(Config{Addr: "127.0.0.1:0", DataDir: dataDir, DBPath: filepath.Join(dataDir, "gpuworks.db"),
		AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026"})
	if cfg.agents, err = agentbin.Prepare(dataDir); err != nil {
		t.Fatal(err)
	}
	runtime := &memberRuntime{bundle: bundle, member: closedMember{cfg: cfg, log: log, events: bus.New()}, refusals: newBusinessRefusals(),
		upgradeHold: newClusterUpgradeHold(nil), route: &memberRoute{}, clock: new(memberClockVerdict), reach: new(memberReachVerdict)}
	closed := newWaitingClosedMemberApp(runtime, nil)
	closed.store = st
	if err := closed.replaceClosedEnrollment(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cache := closed.materials.Digests.Load(); cache != nil {
			cache.Close()
		}
	})

	staged, err := closed.assembleBusinessGeneration(bundle, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closed.discardBusinessGeneration(staged) })
	if staged.materials.Lent != closed.materialPointers() {
		t.Fatal("the assembled generation does not read the closed member's material service pointers")
	}
	// The replication loop's install, run on the generation, takes nothing.
	staged.installMaterialService(owner.materialReceiver)
	if staged.materials.Digests.Load() != nil || staged.materials.Holders.Load() != nil {
		t.Fatal("the assembled generation keeps material service state of its own")
	}
	if staged.currentMaterialDigests() == nil || staged.currentMaterialDigests() != closed.materials.Digests.Load() {
		t.Fatal("the assembled generation does not answer from the closed member's digest cache")
	}
	if staged.currentMaterialHolders() == nil || staged.currentMaterialHolders() != closed.materials.Holders.Load() {
		t.Fatal("the assembled generation does not hold copies in the closed member's holder state")
	}
}
