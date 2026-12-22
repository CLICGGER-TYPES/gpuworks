//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A caller that judges before any pass began (a cycle run outside the
// replication loop) judges as the first pass: the first sighting, then a
// stable file after the next pass.
func TestMaterialScanStabilityJudgesBeforeTheFirstPass(t *testing.T) {
	var s materialScanStability
	facts := map[string]materialScanFacts{"dl/agent": materials.NewMaterialScanFacts("a", 1, time.Unix(1700000000, 0), false)}
	if stable, reached := s.Judge(facts); len(stable) != 0 || len(reached) != 0 {
		t.Fatalf("judgment before any pass: stable=%v reached=%v, want neither", stable, reached)
	}
	s.Begin()
	if stable, _ := s.Judge(facts); !slices.Equal(stable, []string{"dl/agent"}) {
		t.Fatalf("the next pass: stable=%v, want dl/agent", stable)
	}
}

// A file is stable when two consecutive passes saw the same facts of it;
// the self-checks within one pass are one sighting. A file that keeps
// changing is reported once it has done so for materialUnstablePasses
// passes in a row, and a file that matches its publication again is
// forgotten (ADR 0148 decision 3).
func TestMaterialScanStabilityNeedsTwoEqualSightings(t *testing.T) {
	var s materialScanStability
	at := time.Unix(1700000000, 0)
	facts := func(digest string, mod int) materialScanFacts {
		return materials.NewMaterialScanFacts(digest, 10, at.Add(time.Duration(mod)*time.Second), false)
	}
	s.Begin()
	if stable, reached := s.Judge(map[string]materialScanFacts{"master.key": facts("a", 0)}); len(stable) != 0 || len(reached) != 0 {
		t.Fatalf("first sighting: stable=%v reached=%v, want neither", stable, reached)
	}
	// The same pass judging again is not a second sighting.
	if stable, _ := s.Judge(map[string]materialScanFacts{"master.key": facts("a", 0)}); len(stable) != 0 {
		t.Fatalf("a second check within one pass: stable=%v, want none", stable)
	}
	s.Begin()
	if stable, _ := s.Judge(map[string]materialScanFacts{"master.key": facts("a", 0)}); !slices.Equal(stable, []string{"master.key"}) {
		t.Fatalf("second equal pass: stable=%v, want master.key", stable)
	}
	// Changing on every pass: unstable, reported once at the third, however
	// often each pass judges.
	var reports []string
	for i := 1; i <= 5; i++ {
		s.Begin()
		for range 3 {
			stable, reached := s.Judge(map[string]materialScanFacts{"master.key": facts("b", i)})
			if len(stable) != 0 {
				t.Fatalf("pass %d: a changing file was stable", i)
			}
			reports = append(reports, reached...)
		}
		if got := s.UnstableCount(); (i >= materialUnstablePasses) != (got == 1) {
			t.Fatalf("pass %d: unstable count %d", i, got)
		}
	}
	if !slices.Equal(reports, []string{"master.key"}) {
		t.Fatalf("reports %v, want master.key once", reports)
	}
	// An absent file is a fact too.
	s.Begin()
	s.Judge(map[string]materialScanFacts{"dl/agent": materials.NewMaterialScanFacts("", 0, time.Time{}, true)})
	s.Begin()
	if stable, _ := s.Judge(map[string]materialScanFacts{"dl/agent": materials.NewMaterialScanFacts("", 0, time.Time{}, true)}); !slices.Equal(stable, []string{"dl/agent"}) {
		t.Fatalf("an absent file seen absent in two passes: stable=%v", stable)
	}
	// Matching the publication again forgets the file: differing once more
	// afterwards is a first sighting.
	s.Begin()
	s.Judge(nil)
	if s.UnstableCount() != 0 {
		t.Fatalf("nothing differs, yet %d files stay unstable", s.UnstableCount())
	}
	s.Begin()
	if stable, _ := s.Judge(map[string]materialScanFacts{"dl/agent": materials.NewMaterialScanFacts("", 0, time.Time{}, true)}); len(stable) != 0 {
		t.Fatalf("a file that matched its publication in between was stable at once: %v", stable)
	}
}

// GWKS-884. A trust-root file that differs from this member's publication is
// a finding only once two self-checks saw the same bytes: while it is being
// written the check is pending and closes nothing, and a stable difference
// still closes.
//
//	go test -tags dqlite,linux,tenantguard -count=1 -run TestOwnMaterialDifferenceClosesOnlyOnceStable ./internal/server/app
func TestOwnMaterialDifferenceClosesOnlyOnceStable(t *testing.T) {
	root, st, _, _ := inventoryIdentityStagingFixture(t)
	const memberID = 7
	key := strings.Repeat("b", 64)
	expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	local, err := persistLocalMaterialInventory(t.Context(), root, st, memberID, inventory)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := buildMaterialManifest(root, inventory, local, expected, memberID, key)
	if err != nil {
		t.Fatal(err)
	}
	var manifest materialManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	replicas := filepath.Join(root, "material-replicas")
	var stability materialScanStability
	judgeInPass := func(newPass bool) error {
		t.Helper()
		if newPass {
			stability.Begin()
		}
		scan, err := InspectRequiredMaterials(t.Context(), root, st)
		if err != nil {
			t.Fatal(err)
		}
		return judgeOwnMaterialAgainstPublication(root, scan, manifest, raw, replicas, expected, memberID, key, &stability)
	}
	judge := func() error { t.Helper(); return judgeInPass(true) }
	if err := judge(); err != nil {
		t.Fatalf("unchanged material: %v", err)
	}
	masterKey := filepath.Join(root, "master.key")
	write := func(content string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(masterKey, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(masterKey, at, at); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().Add(-time.Hour)
	write("half written", start)
	err = judge()
	if !errors.Is(err, errMaterialOwnRewritten) || materialReplicationFailureInvalidates(err) {
		t.Fatalf("first sight of a changed master key: %v, want pending errMaterialOwnRewritten", err)
	}
	write("fully written", start.Add(time.Second))
	if err := judge(); !errors.Is(err, errMaterialOwnRewritten) {
		t.Fatalf("a master key changed again: %v, want pending", err)
	}
	// The periodic check reads the files again later in the same pass,
	// after asking the peers: one pass is one sighting, still pending.
	if err := judgeInPass(false); !errors.Is(err, errMaterialOwnRewritten) {
		t.Fatalf("a master key judged twice in one pass: %v, want pending", err)
	}
	err = judge()
	if err == nil || errors.Is(err, errMaterialOwnRewritten) || !materialReplicationFailureInvalidates(err) {
		t.Fatalf("a master key that settled on other bytes: %v, want a closing finding", err)
	}
	// Restored to the published bytes, the record forgets it.
	write("inventory fixture master", start.Add(2*time.Second))
	if err := judge(); err != nil {
		t.Fatalf("restored master key: %v", err)
	}
	if stability.UnstableCount() != 0 {
		t.Fatal("a restored file stayed unstable")
	}
}

// GWKS-1169 unit test: copy-time local digest mismatches (including files whose
// size and mtime never changed) are counted per file across passes, survive
// judge(nil) when scan matches publication, deduplicate with judge's unstable
// set, reach material_unstable at materialUnstablePasses, and clear once a pass
// reads stable bytes.
func TestMaterialScanStabilityRecordsLocalDigestMismatch(t *testing.T) {
	var s materialScanStability
	const rel = "dl/tiny-agent"

	for pass := 1; pass < materialUnstablePasses; pass++ {
		s.Begin()
		// Scan matched publication on this pass; judge(nil) must not clear
		// an ongoing copy-mismatch streak.
		s.Judge(nil)
		if reached := s.RecordMismatch(rel); reached {
			t.Fatalf("pass %d: reached unstable too early", pass)
		}
		// Duplicate sighting within the same pass counts once.
		if reached := s.RecordMismatch(rel); reached {
			t.Fatalf("pass %d: duplicate sighting in same pass should not increment", pass)
		}
		if got := s.UnstableCount(); got != 0 {
			t.Fatalf("pass %d: unstableCount() = %d, want 0", pass, got)
		}
	}

	s.Begin()
	s.Judge(nil)
	if reached := s.RecordMismatch(rel); !reached {
		t.Fatalf("pass %d: expected recordMismatch to reach materialUnstablePasses", materialUnstablePasses)
	}
	if got := s.UnstableCount(); got != 1 {
		t.Fatalf("at threshold: unstableCount() = %d, want 1", got)
	}
	if byClass := s.UnstableByClass(); byClass[MaterialAgentOverride] != 1 || len(byClass) != 1 {
		t.Fatalf("at threshold: unstableByClass() = %+v, want {agent-override: 1}", byClass)
	}

	// Next pass still mismatching stays counted and does not re-trigger reached.
	s.Begin()
	s.Judge(nil)
	if reached := s.RecordMismatch(rel); reached {
		t.Fatal("pass after threshold should not re-trigger reached")
	}
	if got := s.UnstableCount(); got != 1 {
		t.Fatalf("after threshold: unstableCount() = %d, want 1", got)
	}

	// A file counted by both judge and mismatch is counted once (no double count).
	for i := 1; i <= materialUnstablePasses; i++ {
		s.Begin()
		s.Judge(map[string]materialScanFacts{
			rel: materials.NewMaterialScanFacts(strings.Repeat(string(rune('a'+i)), 64), int64(i), time.Time{}, false),
		})
	}
	if got := s.UnstableCount(); got != 1 {
		t.Fatalf("both unstable and mismatch for same file: unstableCount() = %d, want 1", got)
	}
	if byClass := s.UnstableByClass(); byClass[MaterialAgentOverride] != 1 {
		t.Fatalf("both unstable and mismatch: unstableByClass() = %+v, want 1", byClass)
	}

	// Clear both -> count drops to 0 and restarts from 1 on next mismatch.
	s.Begin()
	s.Judge(nil)
	s.ClearMismatches()
	if got := s.UnstableCount(); got != 0 {
		t.Fatalf("after clear: unstableCount() = %d, want 0", got)
	}
	if byClass := s.UnstableByClass(); len(byClass) != 0 {
		t.Fatalf("after clear: unstableByClass() = %+v, want empty", byClass)
	}
	s.Begin()
	if reached := s.RecordMismatch(rel); reached || s.UnstableCount() != 0 {
		t.Fatalf("first mismatch after clear should restart at 1: reached=%t count=%d", reached, s.UnstableCount())
	}
}

// GWKS-1169 cycle unit test: injecting a materialLocalDigestMismatch with
// identical size and mtime across passes via replicateMaterialCycleWith stays
// pending_rewritten (never closes), resets when an intermediate pass succeeds,
// reaches material_unstable=1 with one throttled Warn after
// materialUnstablePasses consecutive mismatches, and clears on recovery.
func TestMaterialCycleSameSizeMtimeDigestMismatchBecomesUnstable(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	overridePath := filepath.Join(dataDir, "dl", "tiny-agent")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o700); err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	if err := os.WriteFile(overridePath, []byte("same-size-bytes-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(overridePath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	a := &App{
		cfg:   Config{DataDir: dataDir},
		store: st,
		log:   newCapturedAllLevelJSONLogger(&logBuf),
	}

	sameFactsMismatch := func() error {
		return (&materialLocalDigestMismatch{
			Class:          MaterialAgentOverride,
			Path:           overridePath,
			ScanSHA256:     strings.Repeat("1", 64),
			ScanSize:       18,
			ScanModTime:    fixedTime,
			CurrentSHA256:  strings.Repeat("2", 64),
			CurrentSize:    18,
			CurrentModTime: fixedTime,
		}).SetErr(errMaterialTransferDigestMismatch)
	}

	runPass := func(fail bool) error {
		t.Helper()
		a.materials.Stability.Begin()
		return a.replicateMaterialCycleWith(t.Context(), nil, 1, "self", store.ClusterIdentity{}, store.ClusterMembershipGrant{}, "", false, true, materialVeto{},
			func(context.Context, string, *store.Store, *enrollmentBundle, uint64, string, store.ClusterIdentity, store.ClusterMembershipGrant, *materialScanStability) (store.MaterialManifestRecord, error) {
				return store.MaterialManifestRecord{}, nil
			},
			func(context.Context, string, *store.Store, *enrollmentBundle, string, bool, *slog.Logger, func(context.Context) error, func(MaterialInventory) error, func(store.MaterialManifestRecord)) error {
				if fail {
					return sameFactsMismatch()
				}
				return nil
			},
		)
	}

	// Passes 1..(N-1): pending_rewritten, not unstable, no Warn.
	for i := 1; i < materialUnstablePasses; i++ {
		err := runPass(true)
		if materialPassOutcomeOf(err) != passPendingRewritten || materialReplicationFailureInvalidates(err) {
			t.Fatalf("pass %d: outcome=%s closes=%t err=%v", i, materialPassOutcomeOf(err), materialReplicationFailureInvalidates(err), err)
		}
		if got := a.materials.Stability.UnstableCount(); got != 0 {
			t.Fatalf("pass %d: unstableCount=%d, want 0", i, got)
		}
	}

	// An intermediate normal pass resets the consecutive mismatch counter.
	if err := runPass(false); err != nil {
		t.Fatalf("intermediate normal pass failed: %v", err)
	}
	if got := a.materials.Stability.UnstableCount(); got != 0 {
		t.Fatalf("after intermediate normal pass: unstableCount=%d, want 0", got)
	}

	// Restarting from 0: another N-1 mismatches must still not trigger unstable.
	for i := 1; i < materialUnstablePasses; i++ {
		if err := runPass(true); materialPassOutcomeOf(err) != passPendingRewritten {
			t.Fatalf("restarted pass %d: outcome=%s err=%v", i, materialPassOutcomeOf(err), err)
		}
		if got := a.materials.Stability.UnstableCount(); got != 0 {
			t.Fatalf("restarted pass %d: unstableCount=%d, want 0", i, got)
		}
	}
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "WARN" {
			t.Fatalf("unexpected early WARN before reaching threshold: %+v", rec)
		}
	}

	// Pass N of the restarted streak: reaches material_unstable=1 and logs 1 Warn.
	if err := runPass(true); materialPassOutcomeOf(err) != passPendingRewritten || materialReplicationFailureInvalidates(err) {
		t.Fatalf("threshold pass: outcome=%s closes=%t err=%v", materialPassOutcomeOf(err), materialReplicationFailureInvalidates(err), err)
	}
	if got := a.materials.Stability.UnstableCount(); got != 1 {
		t.Fatalf("at threshold: unstableCount=%d, want 1", got)
	}
	obs := a.memberMaterialsObservation(time.Now().UTC())
	if obs == nil || obs.Unstable[string(MaterialAgentOverride)] != 1 {
		t.Fatalf("memberMaterialsObservation = %+v, want agent-override=1", obs)
	}

	// One more mismatch pass stays throttled (still only 1 Warn).
	if err := runPass(true); materialPassOutcomeOf(err) != passPendingRewritten {
		t.Fatalf("extra mismatch pass: outcome=%s err=%v", materialPassOutcomeOf(err), err)
	}
	var warns []capturedMaterialLogRecord
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "WARN" {
			warns = append(warns, rec)
		}
	}
	if len(warns) != 1 || warns[0].Files != 1 {
		t.Fatalf("expected 1 throttled WARN with files=1, got %+v", warns)
	}

	// Recovery pass clears unstable count and emits recovery Info.
	if err := runPass(false); err != nil {
		t.Fatalf("recovery pass failed: %v", err)
	}
	if got := a.materials.Stability.UnstableCount(); got != 0 {
		t.Fatalf("after recovery: unstableCount=%d, want 0", got)
	}
	if obs := a.memberMaterialsObservation(time.Now().UTC()); obs != nil {
		t.Fatalf("after recovery: memberMaterialsObservation = %+v, want nil", obs)
	}
	var infos int
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "INFO" && strings.Contains(rec.Msg, "stable again") {
			infos++
		}
	}
	if infos != 1 {
		t.Fatalf("expected 1 recovery INFO log, got %d", infos)
	}
}

// GWKS-1169: recording a copy mismatch on one file must never wipe another
// file's in-flight mismatch streak; only copying a file cleanly (or completing
// all local copies) clears its mismatch count.
func TestMaterialScanStabilityMultiFileMismatchPreservesUnrelatedStreaks(t *testing.T) {
	var s materialScanStability
	const fileA = "dl/a-override"
	const fileB = "dl/b-override"

	s.Begin()
	if s.RecordMismatch(fileA) {
		t.Fatal("pass 1: fileA reached unstable too early")
	}
	s.Begin()
	// fileB fails on pass 2; fileA's streak of 1 must survive untouched.
	if s.RecordMismatch(fileB) {
		t.Fatal("pass 2: fileB reached unstable too early")
	}
	s.Begin()
	if s.RecordMismatch(fileA) {
		t.Fatal("pass 3: fileA should be at 2, not reached")
	}
	s.Begin()
	// Pass 4: fileA reaches 3 (materialUnstablePasses), while fileB stays at 1.
	if !s.RecordMismatch(fileA) || s.UnstableCount() != 1 {
		t.Fatalf("pass 4: fileA should reach unstable (count=%d)", s.UnstableCount())
	}

	// Pass 5: fileA copies cleanly (cleared individually), fileB mismatches -> 2.
	s.Begin()
	s.ClearMismatchPath(fileA)
	if s.RecordMismatch(fileB) || s.UnstableCount() != 0 {
		t.Fatalf("pass 5: fileA cleared and fileB at 2 should leave unstableCount=0, got %d", s.UnstableCount())
	}

	// Pass 6: fileB reaches 3 (proving its earlier passes were preserved).
	s.Begin()
	if !s.RecordMismatch(fileB) || s.UnstableCount() != 1 {
		t.Fatalf("pass 6: fileB should reach unstable (count=%d)", s.UnstableCount())
	}
}

// GWKS-1169: when persistLocalMaterialInventory succeeds cleanly and a later
// peer replication step fails, mismatch streaks clear immediately; when a pass
// aborts before persistLocalMaterialInventory completes, mismatch streaks stay.
func TestMaterialCycleClearsMismatchOnCleanLocalCopyEvenWhenPeerFails(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	overridePath := filepath.Join(dataDir, "dl", "tiny-agent")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o700); err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	if err := os.WriteFile(overridePath, []byte("same-size-bytes-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(overridePath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	a := &App{
		cfg:   Config{DataDir: dataDir},
		store: st,
		log:   newCapturedAllLevelJSONLogger(&logBuf),
	}

	run := func(fn func(context.Context) error) error {
		t.Helper()
		a.materials.Stability.Begin()
		return a.replicateMaterialCycleWith(t.Context(), nil, 1, "self", store.ClusterIdentity{}, store.ClusterMembershipGrant{}, "", false, true, materialVeto{},
			func(context.Context, string, *store.Store, *enrollmentBundle, uint64, string, store.ClusterIdentity, store.ClusterMembershipGrant, *materialScanStability) (store.MaterialManifestRecord, error) {
				return store.MaterialManifestRecord{}, nil
			},
			func(runCtx context.Context, _ string, _ *store.Store, _ *enrollmentBundle, _ string, _ bool, _ *slog.Logger, _ func(context.Context) error, _ func(MaterialInventory) error, _ func(store.MaterialManifestRecord)) error {
				return fn(runCtx)
			},
		)
	}

	mismatchErr := (&materialLocalDigestMismatch{
		Class: MaterialAgentOverride, Path: overridePath,
		ScanSHA256: strings.Repeat("1", 64), ScanSize: 18, ScanModTime: fixedTime,
		CurrentSHA256: strings.Repeat("2", 64), CurrentSize: 18, CurrentModTime: fixedTime,
	}).SetErr(errMaterialTransferDigestMismatch)
	for range materialUnstablePasses {
		if err := run(func(context.Context) error { return mismatchErr }); materialPassOutcomeOf(err) != passPendingRewritten {
			t.Fatalf("unexpected mismatch pass err: %v", err)
		}
	}
	if got := a.materials.Stability.UnstableCount(); got != 1 {
		t.Fatalf("at threshold: unstableCount=%d, want 1", got)
	}

	// Aborting before local copy finishes must preserve the unstable count.
	if err := run(func(context.Context) error { return errors.New("leader temporarily unavailable") }); err == nil {
		t.Fatal("expected pre-copy error")
	}
	if got := a.materials.Stability.UnstableCount(); got != 1 {
		t.Fatalf("pre-copy abort cleared unstableCount: got %d, want 1", got)
	}

	// Clean local copy followed by peer replication failure must clear unstableCount immediately.
	if err := run(func(runCtx context.Context) error {
		observeLocalMaterialFileCopied(runCtx, overridePath)
		observeLocalMaterialInventoryCopied(runCtx)
		return store.ErrMaterialManifestNoMajority
	}); !errors.Is(err, store.ErrMaterialManifestNoMajority) {
		t.Fatalf("expected peer majority error, got %v", err)
	}
	if got := a.materials.Stability.UnstableCount(); got != 0 {
		t.Fatalf("after clean local copy + peer failure: unstableCount=%d, want 0", got)
	}
	var recovered int
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level == "INFO" && strings.Contains(rec.Msg, "stable again") {
			recovered++
		}
	}
	if recovered != 1 {
		t.Fatalf("expected 1 stability recovery INFO log, got %d", recovered)
	}
}

// GWKS-1168 & GWKS-1169: a clean startup or periodic restart check clears both
// materialPeerNotReceived and materialStability copy-mismatch streaks.
func TestMaterialRestartConfirmedClearsMismatchAndPeerNotReceived(t *testing.T) {
	var logBuf bytes.Buffer
	a := &App{log: newCapturedAllLevelJSONLogger(&logBuf)}
	digest := strings.Repeat("c", 64)
	refusalErr := materials.NewReceiverStatusFull(503, "material manifest has not been received", messages.ErrorMaterialManifestNotReceived, false)
	for range materialUnstablePasses {
		a.materials.Stability.Begin()
		a.materials.Stability.RecordMismatch("dl/tiny-agent")
		a.materials.PeerNotReceived.ObserveRefusal(2, digest, refusalErr, a.log)
	}
	a.materialUnstableObserved(time.Now().UTC(), a.materials.Stability.UnstableCount())
	if a.materials.Stability.UnstableCount() != 1 || a.materials.PeerNotReceived.Count() != 1 {
		t.Fatalf("precondition: unstable=%d peerStuck=%d, want 1 and 1",
			a.materials.Stability.UnstableCount(), a.materials.PeerNotReceived.Count())
	}

	a.materialRestartConfirmed([]store.ClusterTransportMember{{ID: 1}, {ID: 2}}, 1, digest)
	if a.materials.Stability.UnstableCount() != 0 || a.materials.PeerNotReceived.Count() != 0 {
		t.Fatalf("after materialRestartConfirmed: unstable=%d peerStuck=%d, want 0 and 0",
			a.materials.Stability.UnstableCount(), a.materials.PeerNotReceived.Count())
	}
	var stableInfo, peerInfo int
	for _, rec := range parseCapturedMaterialLogs(t, &logBuf) {
		if rec.Level != "INFO" {
			continue
		}
		if strings.Contains(rec.Msg, "stable again") {
			stableInfo++
		}
		if strings.Contains(rec.Msg, "confirmed the pushed material manifest again") {
			peerInfo++
		}
	}
	if stableInfo != 1 || peerInfo != 1 {
		t.Fatalf("expected 1 stability Info and 1 peer recovery Info, got stable=%d peer=%d", stableInfo, peerInfo)
	}
}
