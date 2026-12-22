//go:build linux && dqlite

package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
	"time"
)

// GWKS-1076. A restored seed is alone in its configuration until its first
// joiner arrives. Its restart check has nothing to compare and closes
// nothing, but every full pass still scans and judges its own trust roots:
// a rewritten agent override closes it, with the verdict enforced when the
// pass publishes the member's own manifest, and intact trust roots leave it
// open (ADR 0148 decision 3).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeALoneMemberJudgesItsOwnTrustRoots ./internal/server/app
func TestNativeALoneMemberJudgesItsOwnTrustRoots(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	for i := range f.bundles {
		// Setup only: on a loaded machine a peer may answer that the
		// manifest changed while it checked; the next pass completes it.
		var err error
		for range 3 {
			if err = replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog()); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	// Member 0 is left alone in its configuration, as a restored seed is.
	for _, i := range []int{2, 1} {
		if err := f.databases[0].Remove(ctx, f.databases[i].ID); err != nil {
			t.Fatalf("removing member %d: %v", i, err)
		}
	}
	m := startVetoMember(t, ctx, f)
	sourceID, sourceKey, expected, grant, err := materialSenderMembers(ctx, f.stores[0], f.bundles[0])
	if err != nil {
		t.Fatal(err)
	}
	members := grant.Authorized()
	if len(members) != 1 || members[0].ID != sourceID {
		t.Fatalf("member 0 is not alone in its configuration: %+v", members)
	}
	// cycle runs the full passes a lone member's loop runs: it has no
	// installed publication to check periodically, so every pass judges
	// its scan. A rewrite first seen is pending; each pass begins a
	// sighting, so a stable rewrite is judged by the next (ADR 0148
	// decision 3).
	cycle := func() error {
		t.Helper()
		var err error
		for range 3 {
			m.a.materials.Stability.Begin()
			if err = m.a.replicateMaterialCycle(ctx, f.bundles[0], sourceID, sourceKey, store.ClusterIdentityToModel(expected), grant, "", true, false, materialVeto{}); err == nil || materialReplicationFailureInvalidates(err) {
				return err
			}
		}
		return err
	}
	materialCheckCloses := func(n int) bool {
		return slices.Contains(m.causesSince(n), closeMaterialCheck)
	}

	// Intact trust roots: nothing closes.
	closesBefore := len(m.causesSince(0))
	if err := cycle(); err != nil {
		t.Fatalf("a lone member's pass over intact trust roots: %v (outcome %q)", err, materialPassOutcomeOf(err))
	}
	if materialCheckCloses(closesBefore) {
		t.Fatalf("a lone member with intact trust roots closed: %v", m.causesSince(closesBefore))
	}

	// The agent override, which every GPU node runs as root, is rewritten.
	override := filepath.Join(f.bundles[0].dataDir, "dl", "tiny-agent")
	if err := os.WriteFile(override, []byte("a rewritten agent override"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(override, old, old); err != nil {
		t.Fatal(err)
	}
	closesBefore = len(m.causesSince(0))
	// The pass closes the member on the verdict and publishes its manifest,
	// which enforces the verdict at that publication; the pass itself then
	// ends without an error.
	if err := cycle(); err != nil {
		t.Fatalf("a lone member's pass over a rewritten agent override: %v (outcome %q), want the verdict enforced at its publication", err, materialPassOutcomeOf(err))
	}
	if !materialCheckCloses(closesBefore) {
		t.Fatalf("a lone member with a rewritten agent override closed with %v, want %s", m.causesSince(closesBefore), closeMaterialCheck)
	}
}

// A legitimate change of a trust root on a lone member, such as an operator
// putting a new agent override in place, closes the member in one pass
// only: the pass that judges the change against the member's own
// publication closes it with material_check_rejected and publishes the new
// manifest, and the passes after it close nothing and publish nothing (ADR
// 0148 decision 3). Its next readiness proof is no verdict either; it is
// not ready only because a proof on the joined runtime waits for a second
// member (membership_too_small), so the member reopens once one is present.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeALoneMemberRepublishesAChangedTrustRootAndClosesInOnePass ./internal/server/app
func TestNativeALoneMemberRepublishesAChangedTrustRootAndClosesInOnePass(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	for i := range f.bundles {
		var err error
		for range 3 {
			if err = replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog()); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	for _, i := range []int{2, 1} {
		if err := f.databases[0].Remove(ctx, f.databases[i].ID); err != nil {
			t.Fatalf("removing member %d: %v", i, err)
		}
	}
	m := startVetoMember(t, ctx, f)
	sourceID, sourceKey, expected, grant, err := materialSenderMembers(ctx, f.stores[0], f.bundles[0])
	if err != nil {
		t.Fatal(err)
	}
	members := grant.Authorized()
	if len(members) != 1 || members[0].ID != sourceID {
		t.Fatalf("member 0 is not alone in its configuration: %+v", members)
	}
	pass := func() error {
		m.a.materials.Stability.Begin()
		return m.a.replicateMaterialCycle(ctx, f.bundles[0], sourceID, sourceKey, store.ClusterIdentityToModel(expected), grant, "", true, false, materialVeto{})
	}
	pointer := func() string {
		record, err := f.stores[0].MaterialManifestBySource(ctx, int64(sourceID))
		if err != nil {
			t.Fatal(err)
		}
		return record.Digest
	}
	if err := pass(); err != nil {
		t.Fatalf("a lone member's pass over intact trust roots: %v", err)
	}
	published := pointer()

	// The operator puts a new agent override in place; it is stable.
	override := filepath.Join(f.bundles[0].dataDir, "dl", "tiny-agent")
	if err := os.WriteFile(override, []byte("a new agent override the operator put in place"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(override, old, old); err != nil {
		t.Fatal(err)
	}
	// A rewrite first seen is pending; the next pass judges it. Only the
	// pass that republishes may close.
	republishedAt := 0
	for n := 1; n <= 3 && republishedAt == 0; n++ {
		closesBefore := len(m.causesSince(0))
		err := pass()
		closes := m.causesSince(closesBefore)
		t.Logf("pass %d after the change: err=%v outcome=%q closes=%v", n, err, materialPassOutcomeOf(err), closes)
		if pointer() == published {
			if len(closes) != 0 || materialReplicationFailureInvalidates(err) {
				t.Fatalf("pass %d closed (%v, %v) without republishing", n, closes, err)
			}
			continue
		}
		republishedAt = n
		if err != nil {
			t.Fatalf("the republishing pass: %v (outcome %q), want the verdict enforced at its publication", err, materialPassOutcomeOf(err))
		}
		if len(closes) == 0 {
			t.Fatal("a changed agent override on a lone member closed nothing")
		}
		for _, cause := range closes {
			if cause != closeMaterialCheck {
				t.Fatalf("a changed agent override on a lone member closed with %v, want only %s", closes, closeMaterialCheck)
			}
		}
	}
	if republishedAt == 0 {
		t.Fatal("a lone member did not republish a changed agent override within three passes")
	}
	if run := f.proveFirst(ctx); run.err != nil || run.ready || run.metrics.FailureStage != string(proofStageMembershipTooSmall) {
		t.Fatalf("the readiness proof after the republication: ready=%v err=%v stage=%q cause=%v, want not ready at %s and no verdict", run.ready, run.err, run.metrics.FailureStage, run.cause, proofStageMembershipTooSmall)
	}
	republished, closed := pointer(), len(m.causesSince(0))
	for n := 1; n <= 2; n++ {
		if err := pass(); err != nil {
			t.Fatalf("pass %d after the republication: %v (outcome %q)", n, err, materialPassOutcomeOf(err))
		}
	}
	if got := m.causesSince(closed); len(got) != 0 || pointer() != republished {
		t.Fatalf("after the republication a lone member closed again (%v) or published again (%s, was %s)", got, pointer(), republished)
	}
}
