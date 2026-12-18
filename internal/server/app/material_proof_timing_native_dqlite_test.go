//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
)

// Realistic standard-tier trust-root renewal benchmark/contract test (GWKS-1093):
// three real dqlite members with master.key, ssh-hostkeys.json,
// compshare-hostkeys.json, and 16 agent-override files under dl/ (including
// nested directories and duplicate-digest entries). With materialdigest.Cache
// warm, routine renewals stay well below standard tier S = 1.5s, emit zero
// slow-renewal Warn logs, and leave proof_renewals nil.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeStandardTierTrustRootRenewalStaysWithinSlowRenewalBudget ./internal/server/app
func TestNativeStandardTierTrustRootRenewalStaysWithinSlowRenewalBudget(t *testing.T) {
	savedTier := cluster.ProcessStorageTier()
	cluster.UseStorageTier(storagetier.Standard)
	t.Cleanup(func() { cluster.UseStorageTier(savedTier) })

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})

	// Populate realistic trust-root files on member 0 before initial replication:
	// ssh-hostkeys.json, compshare-hostkeys.json, and 16 dl/ agent overrides.
	seedDir := f.bundles[0].dataDir
	for rel, body := range map[string][]byte{
		"ssh-hostkeys.json":       []byte(`{"version":1,"hosts":{"10.0.0.1:22":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIexample1"}}`),
		"compshare-hostkeys.json": []byte(`{"version":1,"hosts":{"10.0.0.2:22":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIexample2"}}`),
	} {
		if err := os.WriteFile(filepath.Join(seedDir, rel), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	sharedOverride := bytes.Repeat([]byte("shared-agent-override-payload-"), 256)
	for i := range 16 {
		rel := fmt.Sprintf("dl/agent-%02d", i)
		body := bytes.Repeat(fmt.Appendf(nil, "agent-override-%02d-", i), 256)
		if i%4 == 0 {
			rel = fmt.Sprintf("dl/arch/v1/shared-%02d", i)
			body = sharedOverride
		}
		full := filepath.Join(seedDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i, bundle := range f.bundles {
		if err := replicateRequiredMaterials(ctx, bundle.dataDir, f.stores[i], bundle, "", true, enrollmentNativeLog()); err != nil {
			t.Fatal(err)
		}
	}
	// Run a second pass on member 0 so every member holds every peer's manifest.
	for i, bundle := range f.bundles {
		if err := replicateRequiredMaterials(ctx, bundle.dataDir, f.stores[i], bundle, "", true, enrollmentNativeLog()); err != nil {
			t.Fatal(err)
		}
	}

	root, err := filepath.EvalSymlinks(seedDir)
	if err != nil {
		t.Fatal(err)
	}
	timing := materialProofTimingFor(storagetier.Standard)
	cache, err := materialdigest.New(root, materialdigest.Options{
		Window:   timing.window(),
		Renewal:  timing.cadence(),
		MaxBytes: maxMaterialReplicaBytes,
		Now:      func() time.Time { return time.Now().Add(time.Minute) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)

	var logBuf bytes.Buffer
	warnLog := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	seed := &App{
		cfg:         Config{DataDir: seedDir},
		store:       f.stores[0],
		log:         warnLog,
		memberState: memberState{joinedClosed: true},
	}
	seed.materialDigests.Store(cache)

	// Warm the digest cache with the initial proof.
	if ready, _, err := seed.CandidateMemberReadyMeasured(ctx); !ready || err != nil {
		t.Fatalf("warm-up proof: ready=%t err=%v", ready, err)
	}

	var observed []CandidateProofMetrics
	eligibility := newJournalledMaterialEligibility(seed, warnLog, time.Now, func(callCtx context.Context) (bool, CandidateProofMetrics, error) {
		ready, m, err := seed.CandidateMemberReadyMeasured(callCtx)
		observed = append(observed, m)
		return ready, m, err
	})

	const rounds = 5
	totals := make([]time.Duration, 0, rounds)
	withinBudget := 0
	slowObserved := 0
	for i := range rounds {
		if ready, err := eligibility.Reprove(ctx); !ready || err != nil {
			t.Fatalf("renewal %d: ready=%t err=%v", i, ready, err)
		}
		m := observed[len(observed)-1]
		t.Logf("renewal %d: total=%s enrollment=%s digest_admission=%s grant=%s pointers=%s local_hash=%s installed_paths=%s remote_batch=%s",
			i, m.Total.Duration, m.Enrollment.Duration, m.DigestAdmission.Duration,
			m.MembershipGrant.Duration, m.PointerCheck.Duration, m.LocalHash.Duration,
			m.InstalledPaths.Duration, m.RemoteBatch.Duration)
		totals = append(totals, m.Total.Duration)
		if m.InstalledPaths.Duration > 250*time.Millisecond {
			t.Fatalf("renewal %d installed_paths took %s, want <= 250ms (metrics=%+v)", i, m.InstalledPaths.Duration, m)
		}
		if m.Total.Duration <= timing.slowRenewal {
			withinBudget++
		} else {
			slowObserved++
		}
	}
	slices.Sort(totals)
	median := totals[len(totals)/2]
	if median > timing.slowRenewal || withinBudget < rounds-1 {
		t.Fatalf("standard-tier trust-root renewals exceeded budget %s: median=%s within=%d/%d totals=%v", timing.slowRenewal, median, withinBudget, rounds, totals)
	}
	// Verify Warn log and healthz counter stay strictly consistent with observed
	// slow rounds (zero on a normal host; matching count if a loaded runner spiked once).
	if slowObserved == 0 {
		if strings.Contains(logBuf.String(), "level=WARN") {
			t.Fatalf("routine standard-tier renewals emitted WARN logs:\n%s", logBuf.String())
		}
		if got := seed.proofRenewalsAnswer(); got != nil {
			t.Fatalf("routine standard-tier renewals recorded slow_renewals: %+v", got)
		}
	} else {
		if got := strings.Count(logBuf.String(), "level=WARN"); got != slowObserved {
			t.Fatalf("slow renewals logged %d WARN lines, want %d:\n%s", got, slowObserved, logBuf.String())
		}
		if got := seed.proofRenewalsAnswer(); got == nil || got.SlowCount != uint64(slowObserved) {
			t.Fatalf("proofRenewalsAnswer = %+v, want SlowCount=%d", got, slowObserved)
		}
	}
}
