package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/version"
)

// Decision 3: assembling a cluster member's business generation materializes
// this binary's embedded inference catalog package locally without writing
// official_catalogs or catalog rows to the database.
func TestBusinessGenerationMaterializesEmbeddedCatalogPackageWithoutWritingDB(t *testing.T) {
	dir := t.TempDir()
	cfg := normalizeRuntimeConfig(Config{
		Addr: "127.0.0.1:0", DataDir: dir,
		DBPath:    filepath.Join(dir, "gpuworks.db"),
		AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026",
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	events := bus.New()
	st, master, err := openCredentialStore(cfg, events, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg.agents, err = agentbin.Prepare(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	ha := generationRuntime{&recordingRuntime{controllerRan: make(chan struct{})}}
	a, err := assembleBusiness(cfg, log, events, st, master, ha)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	_, embeddedDigest, err := seed.Package()
	if err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(dir, "catalog-packages", embeddedDigest)
	if info, err := os.Stat(pkgDir); err != nil || !info.IsDir() {
		t.Fatalf("embedded catalog package not materialized at %s: %v", pkgDir, err)
	}
	if _, _, err := inferencecatalog.LoadPackageTolerant(os.DirFS(pkgDir)); err != nil {
		t.Fatalf("materialized embedded catalog package invalid: %v", err)
	}
	state, err := st.OfficialCatalogState()
	if err != nil {
		t.Fatal(err)
	}
	if state.SeededBuild != "" || state.ImageCatalogVersion != "" {
		t.Fatalf("generation assembly wrote official_catalogs = %+v; want untouched", state)
	}
	if digest, err := st.UpstreamInferencePackageDigest(); err != nil || digest != "" {
		t.Fatalf("generation assembly wrote upstream inference digest = %q (%v); want empty", digest, err)
	}
}

// Decisions 1 & 4: when official_catalogs.seeded_build already matches this
// build at term start, the leader writes nothing and does not query peers.
func TestEmbeddedCatalogReplaySameBuildNoOp(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "rel-same"

	if err := st.RecordEmbeddedCatalogsApplied(version.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := imagecatalog.ImportManifest(st.ImageCatalogRepo(), []byte(onlineImageCatalog)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordImageCatalogImport("2026-10-11.0nl1ne00", false); err != nil {
		t.Fatal(err)
	}

	var checkCalls atomic.Int32
	var state catalogReplayState
	runEmbeddedCatalogReplay(t.Context(), st, &state, embeddedCatalogReplayConfig{
		checkInterval: 10 * time.Millisecond,
		checkBuilds: func(context.Context) clusterBuildCheck {
			checkCalls.Add(1)
			return clusterBuildCheck{Uniform: true, Total: 3, Matching: 3}
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if checkCalls.Load() != 0 {
		t.Fatalf("checkBuilds called %d times on same build; want 0", checkCalls.Load())
	}
	if snap := state.snapshot(); snap != nil {
		t.Fatalf("unexpected waiting snapshot = %+v", snap)
	}
	got, err := st.OfficialCatalogState()
	if err != nil || got.ImageCatalogVersion != "2026-10-11.0nl1ne00" {
		t.Fatalf("online image catalog was not preserved: %+v (%v)", got, err)
	}
}

// Decisions 1 & 2: while any member reports a different build or fails to
// answer, replay holds off and exposes waiting visibility (snapshot + log);
// once all members answer with the leader's build, replay runs and stamps
// seeded_build.
func TestEmbeddedCatalogReplayWaitsOnMixedAndUnansweredThenReplays(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "rel-new"

	const oldBuild = "rel-old (abc000, 2026-12-01)"
	if err := st.RecordEmbeddedCatalogsApplied(oldBuild); err != nil {
		t.Fatal(err)
	}
	if _, err := imagecatalog.ImportManifest(st.ImageCatalogRepo(), []byte(onlineImageCatalog)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordImageCatalogImport("2026-10-11.0nl1ne00", false); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	current := clusterBuildCheck{
		Uniform:    false,
		Reason:     catalogReplayReasonMembersNotUniform,
		Total:      3,
		Matching:   2,
		Mismatched: []string{"3 10.0.0.13:9061"},
	}
	var checks atomic.Int32
	var state catalogReplayState
	var logged catalogLogBuffer
	log := slog.New(slog.NewTextHandler(&logged, nil))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runEmbeddedCatalogReplay(ctx, st, &state, embeddedCatalogReplayConfig{
			checkInterval: 15 * time.Millisecond,
			checkBuilds: func(context.Context) clusterBuildCheck {
				checks.Add(1)
				mu.Lock()
				defer mu.Unlock()
				return current
			},
		}, log)
	}()

	waitCatalogReplay(t, "mixed-build waiting state", func() bool {
		snap := state.snapshot()
		return checks.Load() >= 2 && snap != nil && snap.State == catalogReplayStateWaiting &&
			len(snap.MismatchedMembers) == 1 && snap.MismatchedMembers[0] == "3 10.0.0.13:9061"
	})
	firstSince := state.snapshot().Since
	if got, err := st.OfficialCatalogState(); err != nil || got.SeededBuild != oldBuild || got.ImageCatalogVersion != "2026-10-11.0nl1ne00" {
		t.Fatalf("replayed while builds were mixed: %+v (%v)", got, err)
	}

	// Member 3 restarts / becomes unreachable: still blocked, waiting reason
	// updates to unanswered while keeping original Since.
	mu.Lock()
	current = clusterBuildCheck{
		Uniform:    false,
		Reason:     catalogReplayReasonMembersNotUniform,
		Total:      3,
		Matching:   2,
		Unanswered: []string{"3 10.0.0.13:9061"},
	}
	mu.Unlock()
	waitCatalogReplay(t, "unanswered waiting state", func() bool {
		snap := state.snapshot()
		return snap != nil && len(snap.MismatchedMembers) == 0 &&
			len(snap.UnansweredMembers) == 1 && snap.UnansweredMembers[0] == "3 10.0.0.13:9061"
	})
	if gotSince := state.snapshot().Since; !gotSince.Equal(firstSince) {
		t.Fatalf("waiting Since reset on status update: got %v, want %v", gotSince, firstSince)
	}
	if got, err := st.OfficialCatalogState(); err != nil || got.SeededBuild != oldBuild {
		t.Fatalf("replayed while a member was unanswered: %+v (%v)", got, err)
	}

	// Member 3 comes back on the leader's build -> replay proceeds.
	mu.Lock()
	current = clusterBuildCheck{Uniform: true, Total: 3, Matching: 3}
	mu.Unlock()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("replay did not finish once all members matched")
	}

	if snap := state.snapshot(); snap != nil {
		t.Fatalf("waiting state not cleared after replay: %+v", snap)
	}
	seedCatalog, err := imagecatalog.Seed()
	if err != nil {
		t.Fatal(err)
	}
	_, embeddedDigest, _, err := seed.Published()
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.OfficialCatalogState()
	if err != nil || got.SeededBuild != version.String() || got.ImageCatalogVersion != seedCatalog.CatalogVersion {
		t.Fatalf("official_catalogs after replay = %+v (%v)", got, err)
	}
	if digest, err := st.UpstreamInferencePackageDigest(); err != nil || digest != embeddedDigest {
		t.Fatalf("upstream inference digest = %q (%v), want %q", digest, err, embeddedDigest)
	}
	out := logged.String()
	for _, want := range []string{
		"embedded catalog replay is waiting for all cluster members to run this build",
		"embedded catalogs replayed for cluster build",
		"mismatched_members",
		"unanswered_members",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("log missing %q:\n%s", want, out)
		}
	}
}

// Unconfirmed membership blocks replay cleanly and clears waiting state when
// the leadership term ends.
func TestEmbeddedCatalogReplayUnconfirmedMembershipBlocksUntilTermEnds(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var state catalogReplayState
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runEmbeddedCatalogReplay(ctx, st, &state, embeddedCatalogReplayConfig{
			checkInterval: 15 * time.Millisecond,
			checkBuilds: func(context.Context) clusterBuildCheck {
				return clusterBuildCheck{Reason: catalogReplayReasonMembershipUnconfirmed}
			},
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	waitCatalogReplay(t, "membership_unconfirmed waiting state", func() bool {
		snap := state.snapshot()
		return snap != nil && snap.Reason == catalogReplayReasonMembershipUnconfirmed
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("replay loop did not stop when term ended")
	}
	if snap := state.snapshot(); snap != nil {
		t.Fatalf("waiting state not cleared on term end: %+v", snap)
	}
	if got, err := st.OfficialCatalogState(); err != nil || got.SeededBuild != "" {
		t.Fatalf("official_catalogs changed while membership unconfirmed: %+v (%v)", got, err)
	}
}

// Consequences: when leadership changes mid-replay before seeded_build is
// recorded, the new leader repeats the replay from the beginning idempotently.
func TestEmbeddedCatalogReplayHandoverRetriesCleanlyOnNewLeader(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "rel-handover"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := st.RecordEmbeddedCatalogsApplied("rel-prev (000, 2026-12-01)"); err != nil {
		t.Fatal(err)
	}

	// Term 1 writes the image catalog via startEmbeddedCatalogs, then loses
	// leadership before embedded.finish writes the inference catalog and
	// stamps seeded_build.
	term1Ctx, term1Cancel := context.WithCancel(t.Context())
	var state1 catalogReplayState
	runEmbeddedCatalogReplay(term1Ctx, st, &state1, embeddedCatalogReplayConfig{
		checkInterval: 10 * time.Millisecond,
		checkBuilds: func(context.Context) clusterBuildCheck {
			return clusterBuildCheck{Uniform: true, Total: 3, Matching: 3}
		},
		replay: func(s *store.Store, l *slog.Logger) (bool, string, error) {
			if _, err := startEmbeddedCatalogs(s, l); err != nil {
				return false, "", err
			}
			term1Cancel()
			return false, "", context.Canceled
		},
	}, log)

	got, err := st.OfficialCatalogState()
	if err != nil {
		t.Fatal(err)
	}
	if got.SeededBuild != "rel-prev (000, 2026-12-01)" {
		t.Fatalf("interrupted term stamped seeded_build = %q", got.SeededBuild)
	}
	if digest, err := st.UpstreamInferencePackageDigest(); err != nil || digest != "" {
		t.Fatalf("interrupted term wrote upstream inference digest = %q (%v)", digest, err)
	}

	// Term 2 on the new leader sees seeded_build still old and completes the
	// replay cleanly.
	var state2 catalogReplayState
	runEmbeddedCatalogReplay(t.Context(), st, &state2, embeddedCatalogReplayConfig{
		checkInterval: 10 * time.Millisecond,
		checkBuilds: func(context.Context) clusterBuildCheck {
			return clusterBuildCheck{Uniform: true, Total: 3, Matching: 3}
		},
	}, log)

	_, embeddedDigest, _, err := seed.Published()
	if err != nil {
		t.Fatal(err)
	}
	got, err = st.OfficialCatalogState()
	if err != nil || got.SeededBuild != version.String() {
		t.Fatalf("new leader did not finish replay: %+v (%v)", got, err)
	}
	if digest, err := st.UpstreamInferencePackageDigest(); err != nil || digest != embeddedDigest {
		t.Fatalf("new leader upstream inference digest = %q (%v), want %q", digest, err, embeddedDigest)
	}
}

// Decision 4: priority order matches single-node (ADR 0040 decision 5) —
// same build preserves last import across leader terms, while a build change
// overwrites uploaded/online catalogs once all members run the new build.
func TestEmbeddedCatalogReplayPreservesPriorityOrderAcrossHandoversAndUpgrades(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	seedCatalog, err := imagecatalog.Seed()
	if err != nil {
		t.Fatal(err)
	}
	_, embeddedDigest, _, err := seed.Published()
	if err != nil {
		t.Fatal(err)
	}
	uniform := func(context.Context) clusterBuildCheck {
		return clusterBuildCheck{Uniform: true, Total: 3, Matching: 3}
	}

	version.Version = "rel-1"
	runEmbeddedCatalogReplay(t.Context(), st, &catalogReplayState{}, embeddedCatalogReplayConfig{checkBuilds: uniform}, log)
	if got, err := st.OfficialCatalogState(); err != nil || got.SeededBuild != version.String() {
		t.Fatalf("build 1 replay = %+v (%v)", got, err)
	}

	// Admin imports an uploaded/online image catalog and inference catalog on rel-1.
	if _, err := imagecatalog.ImportManifest(st.ImageCatalogRepo(), []byte(onlineImageCatalog)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordImageCatalogImport("2026-10-11.0nl1ne00", true); err != nil {
		t.Fatal(err)
	}
	onlineDigest := strings.Repeat("cd", 32)
	if err := st.DB().Model(&store.InferenceSpecRow{}).Where("source = ?", "upstream").Update("package_digest", onlineDigest).Error; err != nil {
		t.Fatal(err)
	}

	// Another leader term on the same build preserves the uploaded/online catalogs.
	runEmbeddedCatalogReplay(t.Context(), st, &catalogReplayState{}, embeddedCatalogReplayConfig{checkBuilds: uniform}, log)
	if got, err := st.OfficialCatalogState(); err != nil || got.ImageCatalogVersion != "2026-10-11.0nl1ne00" || !got.ImageCatalogUploaded {
		t.Fatalf("same-build handover overwrote uploaded image catalog: %+v (%v)", got, err)
	}
	if digest, err := st.UpstreamInferencePackageDigest(); err != nil || digest != onlineDigest {
		t.Fatalf("same-build handover overwrote inference catalog: %q (%v)", digest, err)
	}

	// Upgrading all members to rel-2 overwrites the uploaded/online catalogs.
	version.Version = "rel-2"
	runEmbeddedCatalogReplay(t.Context(), st, &catalogReplayState{}, embeddedCatalogReplayConfig{checkBuilds: uniform}, log)
	if got, err := st.OfficialCatalogState(); err != nil || got.SeededBuild != version.String() || got.ImageCatalogVersion != seedCatalog.CatalogVersion || got.ImageCatalogUploaded {
		t.Fatalf("build 2 replay = %+v (%v)", got, err)
	}
	if digest, err := st.UpstreamInferencePackageDigest(); err != nil || digest != embeddedDigest {
		t.Fatalf("build 2 upstream inference digest = %q (%v), want %q", digest, err, embeddedDigest)
	}
}

// When builds become uniform and replay fails transiently (e.g. database busy),
// the waiting snapshot clears stale mismatched/unanswered members and switches
// to replay_retry so /api/v1/healthz does not blame already-upgraded members.
func TestEmbeddedCatalogReplayClearsStaleMembersDuringReplayRetryBackoff(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "rel-retry"
	const oldBuild = "rel-old (000, 2026-12-01)"
	if err := st.RecordEmbeddedCatalogsApplied(oldBuild); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	current := clusterBuildCheck{
		Uniform:    false,
		Reason:     catalogReplayReasonMembersNotUniform,
		Total:      3,
		Matching:   2,
		Mismatched: []string{"3 10.0.0.13:9061"},
	}
	var replayAttempts atomic.Int32
	unblockRetry := make(chan struct{})
	var state catalogReplayState

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runEmbeddedCatalogReplay(ctx, st, &state, embeddedCatalogReplayConfig{
			checkInterval:  15 * time.Millisecond,
			initialBackoff: 200 * time.Millisecond,
			checkBuilds: func(context.Context) clusterBuildCheck {
				mu.Lock()
				defer mu.Unlock()
				return current
			},
			replay: func(s *store.Store, l *slog.Logger) (bool, string, error) {
				if replayAttempts.Add(1) == 1 {
					return false, "", errors.New("database is locked")
				}
				<-unblockRetry
				return replayEmbeddedCatalogs(s, l)
			},
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	waitCatalogReplay(t, "stale mismatched member recorded", func() bool {
		snap := state.snapshot()
		return snap != nil && len(snap.MismatchedMembers) == 1 && snap.MatchingMembers == 2
	})
	firstSince := state.snapshot().Since

	// All members now match, triggering the first (failing) replay attempt.
	mu.Lock()
	current = clusterBuildCheck{Uniform: true, Total: 3, Matching: 3}
	mu.Unlock()

	waitCatalogReplay(t, "replay_retry clears stale members", func() bool {
		snap := state.snapshot()
		return replayAttempts.Load() >= 1 && snap != nil &&
			snap.State == catalogReplayStateWaiting &&
			snap.Reason == catalogReplayReasonReplayRetry &&
			snap.TotalMembers == 3 &&
			snap.MatchingMembers == 3 &&
			len(snap.MismatchedMembers) == 0 &&
			len(snap.UnansweredMembers) == 0
	})
	if gotSince := state.snapshot().Since; !gotSince.Equal(firstSince) {
		t.Fatalf("replay_retry reset Since: got %v, want %v", gotSince, firstSince)
	}

	close(unblockRetry)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("replay did not succeed on retry")
	}
	if snap := state.snapshot(); snap != nil {
		t.Fatalf("waiting state not cleared after retry succeeded: %+v", snap)
	}
	if got, err := st.OfficialCatalogState(); err != nil || got.SeededBuild != version.String() {
		t.Fatalf("official_catalogs after retry = %+v (%v)", got, err)
	}
}

func waitCatalogReplay(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type catalogLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *catalogLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *catalogLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
