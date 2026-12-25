//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-800: only a verdict closes a member (ADR 0095 decision 3). New
// material arriving from another member is not one: the bytes are added
// beside the ones a proof checked, never in their place, so they cannot make
// a finished proof false. The closed member's receiver, as the member
// assembles it, therefore leaves admission open when it takes new bytes.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestAMemberReceivingNewMaterialStaysAdmitted ./internal/server/app
func TestAMemberReceivingNewMaterialStaysAdmitted(t *testing.T) {
	a, bundle := joinedMaterialAssemblyFixture(t)
	eligibility := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, time.Hour)
	a.materialEligibilityMu.Lock()
	a.materialEligibility = eligibility
	a.materialEligibilityMu.Unlock()
	var closes []admissionCloseCause
	if err := a.assembleClosedMemberMaterials(t.Context(), bundle, false); err != nil {
		t.Fatal(err)
	}
	// After assembly, which installs its own close callback: record every
	// close the receiver could still cause.
	eligibility.SetOnInvalidated(func(cause admissionCloseCause) { closes = append(closes, cause) })
	if ready, err := eligibility.Reprove(t.Context()); err != nil || !ready {
		t.Fatalf("initial proof: ready=%v err=%v", ready, err)
	}
	receiver := a.enrollment.materialReceiver
	if receiver == nil {
		t.Fatal("the assembled member has no material receiver")
	}
	for i, body := range [][]byte{[]byte("a model logo another member registered"), []byte("a reformatted member configuration")} {
		if _, err := receiver.Receive(t.Context(), materialTestDigest(body), bytes.NewReader(body)); err != nil {
			t.Fatalf("receive %d: %v", i, err)
		}
		if !eligibility.Eligible() || len(closes) != 0 {
			t.Fatalf("receiving new material bytes %d closed the member: eligible=%v closes=%v", i, eligibility.Eligible(), closes)
		}
	}
}

// GWKS-800 on three native members, as found on a three-member test cluster: one member
// registers a model with a logo, and the others come to hold it. Before the
// fix the source closed itself when it uploaded and published
// (material_installed); the receivers' close (material_received) is pinned
// on the assembled receiver above. The source's own proof never reads its
// own pointer, so its close protected nothing. Its replication loop runs as
// in production here. The logo is data (ADR 0148 decisions 1 and 2): the
// loop publishes no manifest for it and keeps a canonical copy, the others'
// full syncs fetch it from there, and nothing closes the source.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeAPublicationOfNewMaterialDoesNotCloseItsSource ./internal/server/app
func TestNativeAPublicationOfNewMaterialDoesNotCloseItsSource(t *testing.T) {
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
	before, err := f.stores[0].MaterialManifestBySource(ctx, int64(f.databases[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	m := startVetoMember(t, ctx, f)
	m.run(ctx)
	m.settle(t, ctx)
	closesBefore := len(m.causesSince(0))

	// The registering member writes the logo, then commits the reference.
	body := []byte("ModelScope avatar of Qwen/Qwen2.5-7B-Instruct")
	name := materialTestDigest(body) + ".jpg"
	for i, bundle := range f.bundles {
		if err := os.MkdirAll(filepath.Join(bundle.dataDir, "model-logos"), 0755); err != nil {
			t.Fatalf("member %d logo directory: %v", i, err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.bundles[0].dataDir, "model-logos", name), body, 0644); err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].DB().WithContext(ctx).Create(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen2.5-7B-Instruct", Revision: "main", Name: "Qwen2.5-7B-Instruct", LogoPath: name}).Error; err != nil {
		t.Fatal(err)
	}
	if ready, err := m.gate.Reprove(ctx); err != nil || !ready {
		t.Fatalf("proof before the publication: ready=%v err=%v", ready, err)
	}

	// Full passes come every five intervals; the others' full syncs fetch
	// the logo once the source's has kept its copy.
	var members materialSyncMembers
	f.followersFetch(t, ctx, &members, filepath.Join("model-logos", name), body, func() string {
		return fmt.Sprintf("closes %v", m.causesSince(closesBefore))
	})
	m.passesEnd(t, ctx, 1)
	if current, err := f.stores[0].MaterialManifestBySource(ctx, int64(f.databases[0].ID)); err != nil || current.Digest != before.Digest {
		t.Fatalf("the source published a manifest for a model logo (changed=%v): %v", current.Digest != before.Digest, err)
	}
	// The gate has no worker renewing it, so its proof may run out; that is
	// the only close allowed.
	if closes := m.causesSince(closesBefore); slices.ContainsFunc(closes, func(c admissionCloseCause) bool { return c != closeProofExpired }) {
		t.Fatalf("a new logo the others fetched closed the source member: %v (pass failures %v)", closes, m.passFailures())
	}
	// Still provable: nothing the passes did left the source unable to prove.
	if ready, err := m.gate.Reprove(ctx); err != nil || !ready {
		t.Fatalf("proof after the others fetched the logo: ready=%v err=%v", ready, err)
	}
}

// GWKS-800 together with GWKS-782, on three native members through the
// production replication loop. A benchmark run whose tokenizer is a server
// file the server does not manage is refused as material (GWKS-782): full
// passes report it and do not publish it, and it is no verdict, so it closes
// nothing. New data beside it, a model logo, then reaches the others through
// their full syncs without a publication (ADR 0148 decisions 1 and 2), and
// that closes nothing either (GWKS-800). The report comes from the full
// pass's completion, so it also pins the cycle's wiring of the completion.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeUnmanagedTokenizerRunsAndNewMaterialCloseNoSource ./internal/server/app
func TestNativeUnmanagedTokenizerRunsAndNewMaterialCloseNoSource(t *testing.T) {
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
	pointer := func() string {
		t.Helper()
		record, err := f.stores[0].MaterialManifestBySource(ctx, int64(f.databases[0].ID))
		if err != nil {
			t.Fatal(err)
		}
		return record.Digest
	}
	published := pointer()

	// The ticket's bad row: a server-origin run naming a server file outside
	// the artifact directory.
	outside := filepath.Join(t.TempDir(), "tokenizer.json")
	if err := os.WriteFile(outside, []byte(`{"model":{"vocab":{"a":0}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run := store.BenchmarkRun{Name: "typed server path", LoadOrigin: "server", TokenizerRef: outside, State: "pending"}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&run, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}

	m := startVetoMember(t, ctx, f)
	m.run(ctx)
	m.settle(t, ctx)
	closesBefore := len(m.causesSince(0))
	unmanagedSince := func() time.Time {
		return m.a.materials.UnmanagedTokenizers.Since()
	}
	// Full passes come every five intervals: wait for one to report the run,
	// then for that pass to end.
	for unmanagedSince().IsZero() {
		select {
		case <-ctx.Done():
			t.Fatalf("no full pass reported the unmanaged tokenizer run (closes %v, pass failures %v)", m.causesSince(closesBefore), m.passFailures())
		case <-time.After(100 * time.Millisecond):
		}
	}
	m.passesEnd(t, ctx, 1)
	if got := pointer(); got != published {
		t.Fatal("the source republished for a run that names no material")
	}

	// New material beside it: the registering member writes the logo, then
	// commits the reference.
	body := []byte("ModelScope avatar of Qwen/Qwen2.5-7B-Instruct")
	name := materialTestDigest(body) + ".jpg"
	for i, bundle := range f.bundles {
		if err := os.MkdirAll(filepath.Join(bundle.dataDir, "model-logos"), 0755); err != nil {
			t.Fatalf("member %d logo directory: %v", i, err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.bundles[0].dataDir, "model-logos", name), body, 0644); err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].DB().WithContext(ctx).Create(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen2.5-7B-Instruct", Revision: "main", Name: "Qwen2.5-7B-Instruct", LogoPath: name}).Error; err != nil {
		t.Fatal(err)
	}
	var members materialSyncMembers
	f.followersFetch(t, ctx, &members, filepath.Join("model-logos", name), body, func() string {
		return fmt.Sprintf("beside the unmanaged run; closes %v, pass failures %v", m.causesSince(closesBefore), m.passFailures())
	})
	m.passesEnd(t, ctx, 1)
	if got := pointer(); got != published {
		t.Fatal("the source published a manifest for a model logo")
	}

	// The gate has no worker renewing it, so its proof may run out; that is
	// the only close allowed.
	if closes := m.causesSince(closesBefore); slices.ContainsFunc(closes, func(c admissionCloseCause) bool { return c != closeProofExpired }) {
		t.Fatalf("the unmanaged run or the new logo closed the source member: %v (pass failures %v)", closes, m.passFailures())
	}
	// The run is still refused as material, and still reported.
	inventory, err := InspectRequiredMaterials(ctx, f.bundles[0].dataDir, f.stores[0])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inventory.UnmanagedTokenizerRuns, []uint{run.ID}) || slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool { return file.Class == MaterialBenchmarkInput }) {
		t.Fatalf("the unmanaged run beside the new logo: unmanaged %v, files %+v", inventory.UnmanagedTokenizerRuns, inventory.Files)
	}
	if unmanagedSince().IsZero() {
		t.Fatal("the full passes stopped reporting the unmanaged run")
	}
	if ready, err := m.gate.Reprove(ctx); err != nil || !ready {
		t.Fatalf("proof after the others fetched the logo: ready=%v err=%v", ready, err)
	}
}

// GWKS-800 review: with the blanket close on publication gone, a pass the
// periodic check skips (a forced installation, a changed membership) must
// still judge this member's own material against its publication. A forced
// cycle that finds only a new logo closes nothing and publishes nothing new,
// since a logo is data the manifest does not list (ADR 0148 decision 2); one that
// finds the member's own configuration rewritten closes on material_check at
// the publication, as the periodic check would (ADR 0095 decision 3), and so
// does the cycle after a membership change that finds it rewritten again.
// Without the judgement those cycles republished the rewritten
// configuration without any verdict.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeAForcedPassStillJudgesItsOwnMaterial ./internal/server/app
func TestNativeAForcedPassStillJudgesItsOwnMaterial(t *testing.T) {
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
	m := startVetoMember(t, ctx, f)
	sourceID, sourceKey, expected, members, err := materialSenderMembers(ctx, f.stores[0], f.bundles[0])
	if err != nil {
		t.Fatal(err)
	}
	pointer := func() string {
		t.Helper()
		record, err := f.stores[0].MaterialManifestBySource(ctx, int64(sourceID))
		if err != nil {
			t.Fatal(err)
		}
		return record.Digest
	}
	// forced runs one cycle as an installation-due pass does: the periodic
	// check is skipped. A peer answering that the manifest changed while it
	// checked is retried, as the loop's next pass would.
	// cycle runs one cycle as the loop runs it. forceInstall is an
	// installation-due pass; sameMembers false is the loop having observed
	// a membership other than the last one. Either skips the periodic check.
	// A peer answering that the manifest changed while it checked is
	// retried, as the loop's next pass would. Each try begins a pass, as
	// each tick of the loop does, so a rewrite first seen pending is judged
	// once it is stable over two passes (ADR 0148 decision 3).
	cycle := func(stage string, sameMembers, forceInstall bool) error {
		t.Helper()
		var err error
		for range 3 {
			m.a.materials.Stability.Begin()
			if ready, proofErr := m.gate.Reprove(ctx); proofErr != nil || !ready {
				t.Fatalf("%s: proof before the cycle: ready=%v err=%v", stage, ready, proofErr)
			}
			if err = m.a.replicateMaterialCycle(ctx, f.bundles[0], sourceID, sourceKey, store.ClusterIdentityToModel(expected), members, pointer(), sameMembers, forceInstall, materialVeto{}); err == nil || materialReplicationFailureInvalidates(err) {
				return err
			}
		}
		return err
	}
	forced := func(stage string) error { return cycle(stage, true, true) }
	nonExpiry := func(closes []admissionCloseCause) []admissionCloseCause {
		return slices.DeleteFunc(closes, func(c admissionCloseCause) bool { return c == closeProofExpired })
	}

	// New material only: a logo another write just referenced.
	body := []byte("ModelScope avatar of Qwen/Qwen2.5-7B-Instruct")
	name := materialTestDigest(body) + ".jpg"
	for i, bundle := range f.bundles {
		if err := os.MkdirAll(filepath.Join(bundle.dataDir, "model-logos"), 0755); err != nil {
			t.Fatalf("member %d logo directory: %v", i, err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.bundles[0].dataDir, "model-logos", name), body, 0644); err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].DB().WithContext(ctx).Create(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen2.5-7B-Instruct", Revision: "main", Name: "Qwen2.5-7B-Instruct", LogoPath: name}).Error; err != nil {
		t.Fatal(err)
	}
	before, closesBefore := pointer(), len(m.causesSince(0))
	if err := forced("new logo"); err != nil {
		t.Fatalf("a forced cycle with a new logo failed: %v", err)
	}
	if pointer() != before {
		t.Fatal("the forced cycle published a new manifest for a logo")
	}
	if closes := nonExpiry(m.causesSince(closesBefore)); len(closes) != 0 {
		t.Fatalf("a forced cycle that found only a new logo closed the member: %v", closes)
	}

	// The member's own configuration rewritten while it runs.
	tier, err := storagetier.Parse("slow-storage@61ms")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordStorageTier(f.bundles[0].dataDir, tier); err != nil {
		t.Fatal(err)
	}
	before, closesBefore = pointer(), len(m.causesSince(0))
	if err := forced("rewritten configuration"); err != nil {
		t.Fatalf("the forced cycle that republished the verdict's material returned %v; the verdict is enforced at the publication", err)
	}
	if pointer() == before {
		t.Fatal("the forced cycle did not republish the rewritten configuration")
	}
	if closes := nonExpiry(m.causesSince(closesBefore)); !slices.Contains(closes, closeMaterialCheck) {
		t.Fatalf("a forced cycle that found this member's own configuration rewritten closed with %v, want %s", closes, closeMaterialCheck)
	}

	// The same rewrite on the cycle after a membership change.
	tier, err = storagetier.Parse("slow-storage@62ms")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordStorageTier(f.bundles[0].dataDir, tier); err != nil {
		t.Fatal(err)
	}
	before, closesBefore = pointer(), len(m.causesSince(0))
	if err := cycle("membership change", false, false); err != nil {
		t.Fatalf("the cycle after a membership change that republished the verdict's material returned %v", err)
	}
	if pointer() == before {
		t.Fatal("the cycle after a membership change did not republish the rewritten configuration")
	}
	if closes := nonExpiry(m.causesSince(closesBefore)); !slices.Contains(closes, closeMaterialCheck) {
		t.Fatalf("the cycle after a membership change that found this member's own configuration rewritten closed with %v, want %s", closes, closeMaterialCheck)
	}
}
