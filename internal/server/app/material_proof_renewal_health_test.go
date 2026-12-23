//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestSlowProofRenewalEmitsWarnLogAndHealthCounter(t *testing.T) {
	savedTier := cluster.ProcessStorageTier()
	cluster.UseStorageTier(storagetier.Standard)
	t.Cleanup(func() { cluster.UseStorageTier(savedTier) })

	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))
	clock := &materialTestClock{now: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)}
	a := &App{log: log}
	// A business generation borrows the closed member's material pointers and
	// must see the same live slow-renewal summary on /api/v1/healthz.
	gen := &App{memberState: memberState{materials: materials.Service{Lent: a.materialPointers()}}}

	var (
		ready   bool
		metrics CandidateProofMetrics
		errVal  error
	)
	eligibility := newJournalledMaterialEligibility(a, log, clock.Now, func(context.Context) (bool, CandidateProofMetrics, error) {
		return ready, metrics, errVal
	})

	// At exactly S (1500ms on standard), the renewal is within budget: no Warn
	// log and no slow-renewal entry in healthz.
	ready = true
	metrics = CandidateProofMetrics{
		Total: CandidateProofStage{Calls: 1, Duration: 1500 * time.Millisecond},
	}
	if ok, err := eligibility.Reprove(t.Context()); !ok || err != nil {
		t.Fatalf("within-budget proof: ready=%t err=%v", ok, err)
	}
	if out.Len() != 0 {
		t.Fatalf("within-budget proof logged at Info/Warn: %s", out.String())
	}
	if got := a.proofRenewalsAnswer(); got != nil {
		t.Fatalf("within-budget proof recorded slow renewal: %+v", got)
	}
	if got := gen.proofRenewalsAnswer(); got != nil {
		t.Fatalf("borrowed generation reported slow renewal before any occurred: %+v", got)
	}

	// Exceeding S (2100ms > 1500ms) emits a Warn log with tier, budget, total,
	// slow_renewals count, and per-stage breakdown, and populates healthz.
	clock.Advance(5 * time.Second)
	metrics = CandidateProofMetrics{
		Total:           CandidateProofStage{Calls: 1, Duration: 2100 * time.Millisecond},
		Enrollment:      CandidateProofStage{Calls: 2, Duration: 30 * time.Millisecond},
		DigestAdmission: CandidateProofStage{Calls: 1, Duration: 40 * time.Millisecond},
		MembershipGrant: CandidateProofStage{Calls: 2, Duration: 200 * time.Millisecond},
		PointerCheck:    CandidateProofStage{Calls: 4, Duration: 50 * time.Millisecond},
		LocalHash:       CandidateProofStage{Calls: 6, Duration: 120 * time.Millisecond},
		InstalledPaths:  CandidateProofStage{Calls: 1, Duration: 650 * time.Millisecond},
		RemoteBatch:     CandidateProofStage{Calls: 1, Duration: 900 * time.Millisecond},
		RemoteProbe:     CandidateProofStage{Calls: 1, Duration: 110 * time.Millisecond},
	}
	if ok, err := eligibility.Reprove(t.Context()); !ok || err != nil {
		t.Fatalf("first slow proof: ready=%t err=%v", ok, err)
	}
	text := out.String()
	for _, want := range []string{
		`level=WARN msg="candidate material proof completed"`,
		"ready=true",
		"tier=standard",
		"slow_renewal_ms=1500",
		"total_ms=2100",
		"slow_renewals=1",
		"enrollment_ms=30",
		"digest_admission_ms=40",
		"membership_grant_ms=200",
		"pointer_check_ms=50",
		"local_hash_ms=120",
		"installed_paths_ms=650",
		"remote_batch_ms=900",
		"remote_probe_ms=110",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("slow proof warn log missing %q:\n%s", want, text)
		}
	}
	wantSnapshot := dto.MemberProofRenewals{
		SlowCount:     1,
		Tier:          "standard",
		SlowRenewalMS: 1500,
		LastTotalMS:   2100,
		LastReady:     true,
		LastStages: dto.MemberProofRenewalStages{
			EnrollmentMS:      30,
			DigestAdmissionMS: 40,
			MembershipGrantMS: 200,
			PointerCheckMS:    50,
			LocalHashMS:       120,
			InstalledPathsMS:  650,
			RemoteBatchMS:     900,
			RemoteProbeMS:     110,
		},
		LastObservedAt: clock.Now().UTC(),
	}
	if got := a.proofRenewalsAnswer(); got == nil || *got != wantSnapshot {
		t.Fatalf("proofRenewalsAnswer = %+v, want %+v", got, wantSnapshot)
	}
	if got := gen.proofRenewalsAnswer(); got == nil || *got != wantSnapshot {
		t.Fatalf("borrowed generation proofRenewalsAnswer = %+v, want %+v", got, wantSnapshot)
	}

	// A second slow renewal (this time failing at installed_paths) increments
	// slow_count to 2 and records the failure stage.
	out.Reset()
	clock.Advance(5 * time.Second)
	ready = false
	errVal = errors.New("storage stall")
	metrics = CandidateProofMetrics{
		FailureStage:   string(proofStageInstalledPaths),
		FailureClass:   "other",
		Total:          CandidateProofStage{Calls: 1, Duration: 3200 * time.Millisecond},
		InstalledPaths: CandidateProofStage{Calls: 1, Duration: 2800 * time.Millisecond},
	}
	if ok, _ := eligibility.Reprove(t.Context()); ok {
		t.Fatal("failed slow proof reported ready")
	}
	text = out.String()
	for _, want := range []string{
		`level=WARN msg="candidate material proof completed"`,
		"ready=false",
		"failure_stage=installed_paths",
		"slow_renewals=2",
		"total_ms=3200",
		"installed_paths_ms=2800",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("second slow proof warn log missing %q:\n%s", want, text)
		}
	}
	got := a.proofRenewalsAnswer()
	if got == nil || got.SlowCount != 2 || got.LastReady || got.LastFailureStage != string(proofStageInstalledPaths) || got.LastTotalMS != 3200 || got.LastStages.InstalledPathsMS != 2800 {
		t.Fatalf("second slow proof snapshot = %+v", got)
	}
	if got := gen.proofRenewalsAnswer(); got == nil || got.SlowCount != 2 {
		t.Fatalf("borrowed generation did not observe updated count: %+v", got)
	}
}

func TestSlowProofRenewalHealthConcurrentAccess(t *testing.T) {
	var h proofRenewalHealth
	const workers = 8
	const perWorker = 50
	var wg sync.WaitGroup
	for g := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range perWorker {
				metrics := CandidateProofMetrics{
					Total:          CandidateProofStage{Calls: 1, Duration: time.Duration(1600+id+i) * time.Millisecond},
					InstalledPaths: CandidateProofStage{Calls: 1, Duration: 400 * time.Millisecond},
					RemoteBatch:    CandidateProofStage{Calls: 1, Duration: 900 * time.Millisecond},
				}
				h.RecordSlow(time.Unix(1000+int64(i), 0), "standard", 1500*time.Millisecond, true, metrics)
				snap := h.Snapshot()
				if snap == nil || snap.SlowCount == 0 || snap.Tier != "standard" {
					t.Errorf("unexpected snapshot during concurrent writes: %+v", snap)
				}
			}
		}(g)
	}
	wg.Wait()
	if got, want := h.SlowCountValue(), uint64(workers*perWorker); got != want {
		t.Fatalf("slowCount = %d, want %d", got, want)
	}
	if snap := h.Snapshot(); snap == nil || snap.SlowCount != uint64(workers*perWorker) {
		t.Fatalf("final snapshot = %+v", snap)
	}
}

func TestInstalledPathsParentRootCachingAndIdentityCheck(t *testing.T) {
	setup := func(t *testing.T) (string, *materialReceiver, materialManifest) {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "material-replicas"), 0700); err != nil {
			t.Fatal(err)
		}
		receiver, err := newMaterialReceiver(filepath.Join(dir, "material-replicas"), 2)
		if err != nil {
			t.Fatal(err)
		}
		files := []struct {
			class MaterialClass
			rel   string
			body  []byte
		}{
			{MaterialMasterSecret, "master.key", []byte("shared master secret")},
			{MaterialSSHHostKeys, "ssh-hostkeys.json", []byte(`{"version":1,"hosts":{}}`)},
		}
		for i := range 8 {
			files = append(files, struct {
				class MaterialClass
				rel   string
				body  []byte
			}{MaterialAgentOverride, fmt.Sprintf("dl/agent-%02d", i), fmt.Appendf(nil, "override-root-%d", i)})
			files = append(files, struct {
				class MaterialClass
				rel   string
				body  []byte
			}{MaterialAgentOverride, fmt.Sprintf("dl/nested/sub/agent-%02d", i), fmt.Appendf(nil, "override-nested-%d", i)})
		}
		manifest := materialManifest{Version: materialManifestVersion, SourceMemberID: 1}
		for _, f := range files {
			full := filepath.Join(dir, filepath.FromSlash(f.rel))
			if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, f.body, 0600); err != nil {
				t.Fatal(err)
			}
			manifest.Files = append(manifest.Files, manifestFile(f.class, f.rel, f.body))
		}
		return dir, receiver, manifest
	}

	t.Run("shared and nested parents pass uncached and cached", func(t *testing.T) {
		dir, receiver, manifest := setup(t)
		if err := checkInstalledMaterialManifest(t.Context(), receiver, manifest); err != nil {
			t.Fatalf("uncached check failed: %v", err)
		}
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		cache, err := materialdigest.New(root, materialdigest.Options{
			Window:   15 * time.Second,
			Renewal:  5 * time.Second,
			MaxBytes: maxMaterialReplicaBytes,
			Now:      func() time.Time { return time.Now().Add(time.Minute) },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cache.Close)
		admitted := make(map[string]int64, len(manifest.Files))
		for _, f := range manifest.Files {
			admitted[f.Path] = f.Bytes
		}
		cache.Admit(cache.BeginAdmission(), admitted)
		ctx := withMaterialDigests(t.Context(), cache)
		if err := checkInstalledMaterialManifest(ctx, receiver, manifest); err != nil {
			t.Fatalf("first cached check failed: %v", err)
		}
		afterFirst := cache.Stats()
		if afterFirst.Reads != int64(len(manifest.Files)) {
			t.Fatalf("first cached check reads = %d, want %d", afterFirst.Reads, len(manifest.Files))
		}
		if err := checkInstalledMaterialManifest(ctx, receiver, manifest); err != nil {
			t.Fatalf("second cached check failed: %v", err)
		}
		afterSecond := cache.Stats()
		if afterSecond.Reads != afterFirst.Reads || afterSecond.Hits < int64(len(manifest.Files)) {
			t.Fatalf("second cached check re-read files: first=%+v second=%+v", afterFirst, afterSecond)
		}
	})

	t.Run("missing parent reports not installed", func(t *testing.T) {
		dir, receiver, manifest := setup(t)
		if err := os.RemoveAll(filepath.Join(dir, "dl/nested")); err != nil {
			t.Fatal(err)
		}
		err := checkInstalledMaterialManifest(t.Context(), receiver, manifest)
		if !errors.Is(err, errMaterialNotInstalled) {
			t.Fatalf("missing parent err = %v, want errMaterialNotInstalled", err)
		}
	})

	t.Run("symlink parent is rejected", func(t *testing.T) {
		dir, receiver, manifest := setup(t)
		moved := filepath.Join(dir, "dl-real")
		if err := os.Rename(filepath.Join(dir, "dl"), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, filepath.Join(dir, "dl")); err != nil {
			t.Fatal(err)
		}
		err := checkInstalledMaterialManifest(t.Context(), receiver, manifest)
		if err == nil || !strings.Contains(err.Error(), "not a plain directory") {
			t.Fatalf("symlink parent err = %v, want plain directory error", err)
		}
	})

	t.Run("mid-loop parent replacement fails closed", func(t *testing.T) {
		dir, receiver, manifest := setup(t)
		recorder := &candidateProofRecorder{}
		var swapped bool
		ctx := &observedMaterialContext{
			Context: context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder),
			trigger: 1,
			// Trigger after master.key, 2 hostkey files, dl/agent-00, and
			// dl/nested/sub/agent-00 have all been hashed so both "dl" and
			// "dl/nested/sub" are cached in installedParentRoots and subsequent
			// files read through the cached parent fds; only verifyUnchanged at
			// the end catches the swap.
			ready: func() bool { return recorder.Snapshot().LocalHash.Calls >= 5 },
			cancel: func() {
				moved := filepath.Join(dir, "dl-moved")
				if err := os.Rename(filepath.Join(dir, "dl"), moved); err != nil {
					t.Error(err)
					return
				}
				if err := os.Mkdir(filepath.Join(dir, "dl"), 0700); err != nil {
					t.Error(err)
					return
				}
				swapped = true
			},
		}
		err := checkInstalledMaterialManifest(ctx, receiver, manifest)
		if !swapped {
			t.Fatal("mid-loop parent swap never triggered")
		}
		if err == nil || !strings.Contains(err.Error(), "installed material parent identity changed") {
			t.Fatalf("mid-loop parent swap err = %v, want parent identity changed", err)
		}
	})

	t.Run("mid-loop intermediate ancestor replacement fails closed", func(t *testing.T) {
		dir, receiver, manifest := setup(t)
		recorder := &candidateProofRecorder{}
		var swapped bool
		ctx := &observedMaterialContext{
			Context: context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder),
			trigger: 1,
			ready:   func() bool { return recorder.Snapshot().LocalHash.Calls >= 5 },
			cancel: func() {
				moved := filepath.Join(dir, "nested-moved")
				if err := os.Rename(filepath.Join(dir, "dl/nested"), moved); err != nil {
					t.Error(err)
					return
				}
				if err := os.Symlink(moved, filepath.Join(dir, "dl/nested")); err != nil {
					t.Error(err)
					return
				}
				swapped = true
			},
		}
		err := checkInstalledMaterialManifest(ctx, receiver, manifest)
		if !swapped {
			t.Fatal("mid-loop intermediate swap never triggered")
		}
		if err == nil || !strings.Contains(err.Error(), "installed material parent identity changed") {
			t.Fatalf("mid-loop intermediate swap err = %v, want parent identity changed", err)
		}
	})
}

func TestMaterialProofFetchBatchLookupAndCrossSourceDedup(t *testing.T) {
	dir := t.TempDir()
	replicas := filepath.Join(dir, "material-replicas")
	if err := os.MkdirAll(replicas, 0700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(memdb.DSN(t, "fetch_batch_dedup"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	receiver, err := newMaterialReceiver(replicas, 2)
	if err != nil {
		t.Fatal(err)
	}

	writeCopy := func(body []byte) (string, string) {
		t.Helper()
		digest := materialTestDigest(body)
		p := filepath.Join(replicas, digest[:2], digest)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0600); err != nil {
			t.Fatal(err)
		}
		return digest, p
	}

	// 1. Batched lookupRowStates across >64 digests (75 total: 70 canonical,
	// 3 non-canonical path rows, 2 unindexed).
	const total = 75
	digests := make([]string, 0, total)
	canonicalRows := make(map[string]string, 70)
	nonCanonical := make(map[string]bool, 3)
	unindexed := make(map[string]bool, 2)
	for i := range total {
		digest, canonicalPath := writeCopy(fmt.Appendf(nil, "batch-item-%03d", i))
		digests = append(digests, digest)
		switch {
		case i < 70:
			canonicalRows[digest] = canonicalPath
		case i < 73:
			nonCanonical[digest] = true
			row := store.MaterialReplica{
				Digest:     digest,
				MemberID:   int64(receiver.MemberID()),
				Path:       filepath.Join(replicas, "wrong", digest),
				RecordedAt: time.Now().UTC(),
			}
			if err := st.DB().WithContext(t.Context()).Create(&row).Error; err != nil {
				t.Fatal(err)
			}
		default:
			unindexed[digest] = true
		}
	}
	if err := st.RecordLocalMaterialReplicaReferences(t.Context(), receiver.MemberID(), canonicalRows); err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: "cluster-1", CAFingerprint: "ca-1", Protocol: 1}
	fetch, done := newMaterialProofFetch(t.Context(), st, nil, receiver, expected, nil)
	defer done()

	states, ok := fetch.LookupRowStates(digests)
	if !ok {
		t.Fatal("lookupRowStates returned ok=false on healthy store")
	}
	for _, digest := range digests {
		got := states[digest]
		switch {
		case canonicalRows[digest] != "":
			if got != fetchRowCanonical {
				t.Fatalf("digest %s state = %d, want fetchRowCanonical", digest, got)
			}
		case nonCanonical[digest]:
			if got != fetchRowNonCanonical {
				t.Fatalf("digest %s state = %d, want fetchRowNonCanonical", digest, got)
			}
		case unindexed[digest]:
			if got != fetchRowUnindexed {
				t.Fatalf("digest %s state = %d, want fetchRowUnindexed", digest, got)
			}
		}
	}

	// 2. Duplicate rows for the same digest are classified as non-canonical.
	dupDigest := digests[0]
	dupPath := canonicalRows[dupDigest]
	dupStates := make(map[string]fetchRowState)
	classifyFetchReplicaRows(replicas, []materialmodel.MaterialReplica{
		{Digest: dupDigest, MemberID: int64(receiver.MemberID()), Path: dupPath},
		{Digest: dupDigest, MemberID: int64(receiver.MemberID()), Path: dupPath},
	}, dupStates)
	if dupStates[dupDigest] != fetchRowNonCanonical {
		t.Fatalf("duplicate rows state = %d, want fetchRowNonCanonical", dupStates[dupDigest])
	}

	// 3. Cross-source verified dedup: two source manifests sharing one override
	// digest only query/verify that digest on the first source.
	master := []byte("shared master")
	sharedBody := []byte("shared agent override across sources")
	sharedDigest, sharedPath := writeCopy(sharedBody)
	buildManifest := func(sourceID uint64, sourceKey string) store.MaterialManifestRecord {
		t.Helper()
		m := materialManifest{
			Version:        materialManifestVersion,
			ClusterID:      expected.ClusterID,
			SourceMemberID: sourceID,
			SourceKey:      sourceKey,
			Classes:        slices.Clone(manifestMaterialClasses),
			Files: []materialManifestFile{
				manifestFile(MaterialAgentOverride, "dl/shared-agent", sharedBody),
				manifestFile(MaterialMasterSecret, "master.key", master),
			},
		}
		slices.SortFunc(m.Files, func(a, b materialManifestFile) int { return strings.Compare(string(a.Class), string(b.Class)) })
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		md, mp := writeCopy(raw)
		if err := st.RecordLocalMaterialReplicaReferences(t.Context(), receiver.MemberID(), map[string]string{md: mp}); err != nil {
			t.Fatal(err)
		}
		return store.MaterialManifestRecord{
			SourceMemberID: int64(sourceID),
			ClusterID:      expected.ClusterID,
			SourceKey:      sourceKey,
			Digest:         md,
			Bytes:          int64(len(raw)),
		}
	}
	if err := st.RecordLocalMaterialReplicaReferences(t.Context(), receiver.MemberID(), map[string]string{sharedDigest: sharedPath}); err != nil {
		t.Fatal(err)
	}
	p1 := buildManifest(1, strings.Repeat("1", 64))
	p3 := buildManifest(3, strings.Repeat("3", 64))

	fetched, err := fetch.Manifest(store.ManifestRecordToModel(p1))
	if fetched || err != nil {
		t.Fatalf("source 1 fetch.manifest: fetched=%t err=%v", fetched, err)
	}
	if !fetch.IsVerified(sharedDigest) {
		t.Fatalf("shared digest %s was not recorded in fetch.verified", sharedDigest)
	}
	// Remove the DB row for sharedDigest before source 3: if source 3 re-queried
	// sharedDigest, it would mark it unindexed; because fetch.verified caches it,
	// source 3 skips the redundant DB lookup and leaves fetch.unindexed empty.
	if err := st.ForgetLocalMaterialCopies(t.Context(), receiver.MemberID(), []string{sharedDigest}); err != nil {
		t.Fatal(err)
	}
	fetched, err = fetch.Manifest(store.ManifestRecordToModel(p3))
	if fetched || err != nil {
		t.Fatalf("source 3 fetch.manifest: fetched=%t err=%v", fetched, err)
	}
	if len(fetch.Unindexed()) != 0 {
		t.Fatalf("source 3 re-queried already-verified shared digest: unindexed=%v", fetch.Unindexed())
	}
}

func TestVerifyReceivedMaterialManifestBytesDeduplicatesIdenticalCopiesAndRejectsConflictingSizes(t *testing.T) {
	run := func(t *testing.T, conflictSecondSize bool) (CandidateProofMetrics, error) {
		t.Helper()
		dir := t.TempDir()
		replicas := filepath.Join(dir, "material-replicas")
		if err := os.MkdirAll(replicas, 0700); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(memdb.DSN(t, fmt.Sprintf("verify_dedup_%t", conflictSecondSize)), bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		receiver, err := newMaterialReceiver(replicas, 2)
		if err != nil {
			t.Fatal(err)
		}
		master := []byte("shared master key")
		if err := os.WriteFile(filepath.Join(dir, "master.key"), master, 0600); err != nil {
			t.Fatal(err)
		}
		body := []byte("identical agent override bytes")
		digest := materialTestDigest(body)
		copyPath := filepath.Join(replicas, digest[:2], digest)
		if err := os.MkdirAll(filepath.Dir(copyPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyPath, body, 0600); err != nil {
			t.Fatal(err)
		}

		second := manifestFile(MaterialAgentOverride, "dl/agent-b", body)
		if conflictSecondSize {
			second.Bytes++
		}
		expected := store.ClusterIdentity{ClusterID: "cluster-1", CAFingerprint: "ca-1", Protocol: 1}
		sourceKey := strings.Repeat("a", 64)
		manifest := materialManifest{
			Version:        materialManifestVersion,
			ClusterID:      expected.ClusterID,
			SourceMemberID: 1,
			SourceKey:      sourceKey,
			Classes:        slices.Clone(manifestMaterialClasses),
			Files: []materialManifestFile{
				manifestFile(MaterialAgentOverride, "dl/agent-a", body),
				second,
				manifestFile(MaterialMasterSecret, "master.key", master),
			},
		}
		slices.SortFunc(manifest.Files, func(a, b materialManifestFile) int {
			if c := strings.Compare(string(a.Class), string(b.Class)); c != 0 {
				return c
			}
			return strings.Compare(a.Path, b.Path)
		})
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		manifestDigest := materialTestDigest(raw)
		manifestPath := filepath.Join(replicas, manifestDigest[:2], manifestDigest)
		if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifestPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := st.RecordLocalMaterialReplicaReferences(t.Context(), receiver.MemberID(), map[string]string{
			manifestDigest: manifestPath,
			digest:         copyPath,
		}); err != nil {
			t.Fatal(err)
		}
		pointer := store.MaterialManifestRecord{
			SourceMemberID: 1,
			ClusterID:      expected.ClusterID,
			SourceKey:      sourceKey,
			Digest:         manifestDigest,
			Bytes:          int64(len(raw)),
		}
		recorder := &candidateProofRecorder{}
		ctx := context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder)
		_, verifyErr := verifyReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer)
		return recorder.Snapshot(), verifyErr
	}

	t.Run("identical digest and size verified once", func(t *testing.T) {
		metrics, err := run(t, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// 1 manifest read + 1 master.key verify + 1 deduplicated canonical copy verify = 3.
		if metrics.LocalHash.Calls != 3 {
			t.Fatalf("LocalHash.Calls = %d, want 3 (deduplicated canonical copy)", metrics.LocalHash.Calls)
		}
	})

	t.Run("same digest with conflicting bytes rejected", func(t *testing.T) {
		_, err := run(t, true)
		if err == nil || !strings.Contains(err.Error(), "different sizes to one digest") {
			t.Fatalf("conflicting bytes err = %v, want different sizes to one digest", err)
		}
	})
}
