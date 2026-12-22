//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1169 real-dqlite regression test: an agent override file whose size and
// modification time stay unchanged while its bytes differ between scan and
// local replica copy produces materialLocalDigestMismatch (pending_rewritten),
// never closes the member, resets its streak on an intermediate clean pass,
// counts as material_unstable=1 with one throttled Warn after
// materialUnstablePasses consecutive mismatches, and clears once stable.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeSameSizeMtimeDigestMismatchCountsAsMaterialUnstable ./internal/server/app
func TestNativeSameSizeMtimeDigestMismatchCountsAsMaterialUnstable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})

	// Leave member 0 alone in its configuration before its first publication
	// so every full pass scans and copies its own trust roots directly.
	for _, i := range []int{2, 1} {
		if err := f.databases[0].Remove(ctx, f.databases[i].ID); err != nil {
			t.Fatalf("removing member %d: %v", i, err)
		}
	}
	sourceID, sourceKey, expected, grant, err := materialSenderMembers(ctx, f.stores[0], f.bundles[0])
	if err != nil {
		t.Fatal(err)
	}

	overridePath := filepath.Join(f.bundles[0].dataDir, "dl", "gwks-1169-override")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o700); err != nil {
		t.Fatal(err)
	}
	fixedMtime := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	bytesA := []byte("gwks-1169-payload-version-alpha!")
	bytesB := []byte("gwks-1169-payload-version-bravo!")
	if len(bytesA) != len(bytesB) {
		t.Fatal("test payloads must have identical size")
	}
	writeFixed := func(body []byte) {
		t.Helper()
		if err := os.WriteFile(overridePath, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(overridePath, fixedMtime, fixedMtime); err != nil {
			t.Fatal(err)
		}
	}
	writeFixed(bytesA)

	var logBuf bytes.Buffer
	a := &App{
		cfg:   Config{DataDir: f.bundles[0].dataDir},
		store: f.stores[0],
		log:   newCapturedAllLevelJSONLogger(&logBuf),
	}

	runCycle := func(flipBetweenScanAndCopy bool) error {
		t.Helper()
		writeFixed(bytesA)
		a.materials.Stability.Begin()
		return a.replicateMaterialCycleWith(ctx, f.bundles[0], sourceID, sourceKey, expected, grant, "", true, false, materialVeto{},
			checkMaterialReplicationRestart,
			func(runCtx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, installedDigest string, forceInstall bool, log *slog.Logger, beforeWarmBatch func(context.Context) error, onScan func(MaterialInventory) error, onPublished func(store.MaterialManifestRecord)) error {
				wrappedScan := func(inv MaterialInventory) error {
					if onScan != nil {
						if err := onScan(inv); err != nil {
							return err
						}
					}
					if flipBetweenScanAndCopy {
						// Rewrite in place with identical size and mtime after
						// scan hashed bytesA and before persistLocalMaterialInventory
						// opens the file to copy it.
						writeFixed(bytesB)
					}
					return nil
				}
				return replicateRequiredMaterialsObserving(runCtx, dataDir, st, bundle, installedDigest, forceInstall, log, beforeWarmBatch, wrappedScan, onPublished)
			},
		)
	}

	assertSameFactsMismatch := func(t *testing.T, err error) {
		t.Helper()
		var mismatch *materialLocalDigestMismatch
		if !errors.As(err, &mismatch) {
			t.Fatalf("expected materialLocalDigestMismatch, got %v", err)
		}
		if mismatch.ScanSize != mismatch.CurrentSize || !mismatch.ScanModTime.Equal(mismatch.CurrentModTime) || mismatch.ScanSHA256 == mismatch.CurrentSHA256 {
			t.Fatalf("expected identical size/mtime with different digest: %+v", mismatch)
		}
		if materialPassOutcomeOf(err) != passPendingRewritten || materialReplicationFailureInvalidates(err) {
			t.Fatalf("outcome=%s closes=%t, want pending_rewritten non-closing", materialPassOutcomeOf(err), materialReplicationFailureInvalidates(err))
		}
	}

	// Passes 1..(N-1) with injected same-size/same-mtime copy mismatch:
	// pending_rewritten, unstableCount remains 0, no Warn yet.
	for i := 1; i < materialUnstablePasses; i++ {
		assertSameFactsMismatch(t, runCycle(true))
		if got := a.materials.Stability.UnstableCount(); got != 0 {
			t.Fatalf("pass %d: unstableCount=%d, want 0", i, got)
		}
	}

	// Intermediate clean pass succeeds and resets the mismatch streak.
	if err := runCycle(false); err != nil {
		t.Fatalf("intermediate clean pass failed: %v", err)
	}
	if got := a.materials.Stability.UnstableCount(); got != 0 {
		t.Fatalf("after intermediate clean pass: unstableCount=%d, want 0", got)
	}

	// Drop member 0's publication row and canonical copy of bytesA so the next
	// passes copy the file fresh from disk while reusing the same App and
	// materialScanStability instance to prove the intermediate clean pass reset
	// the consecutive mismatch count.
	if err := f.stores[0].DB().WithContext(ctx).Where("source_member_id = ?", int64(sourceID)).Delete(&store.MaterialManifestRecord{}).Error; err != nil {
		t.Fatal(err)
	}
	digestA := materialTestDigest(bytesA)
	if err := os.Remove(filepath.Join(f.bundles[0].dataDir, "material-replicas", digestA[:2], digestA)); err != nil {
		t.Fatal(err)
	}

	// Restarted streak: N-1 mismatches still have unstableCount=0 and 0 Warns.
	for i := 1; i < materialUnstablePasses; i++ {
		assertSameFactsMismatch(t, runCycle(true))
		if got := a.materials.Stability.UnstableCount(); got != 0 {
			t.Fatalf("restarted pass %d: unstableCount=%d, want 0", i, got)
		}
	}
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "WARN" {
			t.Fatalf("unexpected early WARN before threshold: %+v", rec)
		}
	}

	// Pass N of the streak: reaches material_unstable=1 and emits 1 Warn.
	assertSameFactsMismatch(t, runCycle(true))
	if got := a.materials.Stability.UnstableCount(); got != 1 {
		t.Fatalf("at threshold: unstableCount=%d, want 1", got)
	}
	obs := a.memberMaterialsObservation(time.Now().UTC())
	if obs == nil || obs.Unstable[string(MaterialAgentOverride)] != 1 {
		t.Fatalf("memberMaterialsObservation = %+v, want agent-override=1", obs)
	}

	// One more mismatch pass stays throttled (still 1 Warn).
	assertSameFactsMismatch(t, runCycle(true))
	var warns []capturedMaterialLogRecord
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "WARN" {
			warns = append(warns, rec)
		}
	}
	if len(warns) != 1 || warns[0].Files != 1 {
		t.Fatalf("expected 1 throttled WARN with files=1, got %+v", warns)
	}

	// Clean pass clears unstable count and reports stability restored.
	if err := runCycle(false); err != nil {
		t.Fatalf("recovery clean pass failed: %v", err)
	}
	if got := a.materials.Stability.UnstableCount(); got != 0 {
		t.Fatalf("after recovery: unstableCount=%d, want 0", got)
	}
	if obs := a.memberMaterialsObservation(time.Now().UTC()); obs != nil {
		t.Fatalf("after recovery: memberMaterialsObservation = %+v, want nil", obs)
	}
}

// GWKS-1169 real-dqlite regression test: in a 3-member cluster, once local copy
// (persistLocalMaterialInventory) copies the previously unstable file cleanly,
// material_unstable clears immediately even when all peers refuse/fail
// replication later in the same pass.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeLocalCopySuccessClearsUnstableEvenWhenPeerFails ./internal/server/app
func TestNativeLocalCopySuccessClearsUnstableEvenWhenPeerFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})

	sourceID, sourceKey, expected, grant, err := materialSenderMembers(ctx, f.stores[0], f.bundles[0])
	if err != nil {
		t.Fatal(err)
	}
	overridePath := filepath.Join(f.bundles[0].dataDir, "dl", "gwks-1169-peerfail")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o700); err != nil {
		t.Fatal(err)
	}
	fixedMtime := time.Date(2026, 12, 19, 11, 30, 0, 0, time.UTC)
	bytesA := []byte("gwks-1169-peerfail-bytes-alpha!!")
	bytesB := []byte("gwks-1169-peerfail-bytes-bravo!!")
	writeFixed := func(body []byte) {
		t.Helper()
		if err := os.WriteFile(overridePath, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(overridePath, fixedMtime, fixedMtime); err != nil {
			t.Fatal(err)
		}
	}

	var logBuf bytes.Buffer
	a := &App{
		cfg:   Config{DataDir: f.bundles[0].dataDir},
		store: f.stores[0],
		log:   newCapturedAllLevelJSONLogger(&logBuf),
	}

	runCycle := func(flipBetweenScanAndCopy bool) error {
		t.Helper()
		writeFixed(bytesA)
		a.materials.Stability.Begin()
		return a.replicateMaterialCycleWith(ctx, f.bundles[0], sourceID, sourceKey, expected, grant, "", false, true, materialVeto{},
			checkMaterialReplicationRestart,
			func(runCtx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, installedDigest string, forceInstall bool, log *slog.Logger, beforeWarmBatch func(context.Context) error, onScan func(MaterialInventory) error, onPublished func(store.MaterialManifestRecord)) error {
				wrappedScan := func(inv MaterialInventory) error {
					if onScan != nil {
						if err := onScan(inv); err != nil {
							return err
						}
					}
					if flipBetweenScanAndCopy {
						writeFixed(bytesB)
					}
					return nil
				}
				return replicateRequiredMaterialsObserving(runCtx, dataDir, st, bundle, installedDigest, forceInstall, log, beforeWarmBatch, wrappedScan, onPublished)
			},
		)
	}

	for range materialUnstablePasses {
		if err := runCycle(true); materialPassOutcomeOf(err) != passPendingRewritten {
			t.Fatalf("expected pending_rewritten mismatch, got %v", err)
		}
	}
	if got := a.materials.Stability.UnstableCount(); got != 1 {
		t.Fatalf("before clean copy: unstableCount=%d, want 1", got)
	}

	// Make both peers unreachable (503 authorization-unavailable) so peer
	// replication fails with ErrMaterialManifestNoMajority AFTER
	// persistLocalMaterialInventory succeeds cleanly.
	f.mu.Lock()
	f.intercept = func(index int, w http.ResponseWriter, _ *http.Request) bool {
		if index == 0 {
			return false
		}
		w.Header().Set(materialRefusalHeader, materialRefusalAuthorization)
		http.Error(w, "peer unavailable", http.StatusServiceUnavailable)
		return true
	}
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.intercept = nil
		f.mu.Unlock()
	})

	err = runCycle(false)
	if !errors.Is(err, store.ErrMaterialManifestNoMajority) {
		t.Fatalf("expected ErrMaterialManifestNoMajority when both peers are unavailable, got %v", err)
	}
	if got := a.materials.Stability.UnstableCount(); got != 0 {
		t.Fatalf("after clean local copy with peer failure: unstableCount=%d, want 0", got)
	}
	if obs := a.memberMaterialsObservation(time.Now().UTC()); obs != nil {
		t.Fatalf("after clean local copy with peer failure: observation=%+v, want nil", obs)
	}
}
