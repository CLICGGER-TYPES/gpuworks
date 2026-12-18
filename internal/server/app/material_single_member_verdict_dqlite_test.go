//go:build linux && dqlite

package app_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// TestRestoredSeedAloneClosesOnTrustRootVerdictAndAutoReopens: a restored seed
// serves alone in the single-member runtime until its first joiner arrives.
//
//   - A pure TOFU append on ssh-hostkeys.json never closes business (GWKS-1163).
//
//   - A negative trust-root verdict (rewritten agent override or tampered
//     trust root) closes business so readyz and business writes refuse instead
//     of returning 200 (GWKS-1160, ADR 0148 decision 3).
//
//   - Once the trust root is republished/repaired and a subsequent clean
//     verification pass succeeds, business automatically reopens (readyz and
//     business writes resume 200) without requiring a process restart.
//
//     GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//     go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestRestoredSeedAloneClosesOnTrustRootVerdictAndAutoReopens$'
func TestRestoredSeedAloneClosesOnTrustRootVerdictAndAutoReopens(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed, second, third := newServedMember(t, "seed", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	seed.seed(t)
	// An agent override and an initial ssh-hostkeys.json on the seed: both are
	// trust roots its manifest lists.
	override := filepath.Join(seed.cfg.DataDir, "dl", "tiny-agent")
	if err := os.MkdirAll(filepath.Dir(override), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(override, []byte("an agent override"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostKeys := filepath.Join(seed.cfg.DataDir, "ssh-hostkeys.json")
	if err := os.WriteFile(hostKeys, []byte(`{"10.0.0.1:22":"SHA256:seed-host-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	formServedCluster(t, seed, second, third)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	backup, err := app.BackupCluster(ctx, seed.cfg, app.ClusterBackupOptions{Dir: t.TempDir(), Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []*servedMember{third, second, seed} {
		m.stop(t)
	}
	if err := os.Rename(seed.cfg.DataDir, seed.cfg.DataDir+".before-restore"); err != nil {
		t.Fatal(err)
	}
	if _, err := app.RestoreClusterMember(ctx, app.Config{DataDir: seed.cfg.DataDir}, backup.Path, app.ClusterRestoreOptions{Timeout: 2 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(override); err != nil {
		t.Fatalf("the restore did not put the agent override back: %v", err)
	}
	seed.start(t)

	logged := func(text string) bool {
		raw, _ := os.ReadFile(seed.log)
		return strings.Contains(string(raw), text)
	}
	serving := func(when string) {
		t.Helper()
		if got := seed.ready(); got != http.StatusOK {
			t.Errorf("readyz %s: %d, want 200", when, got)
		}
		status, _, body := seed.callOnce(t, http.MethodPost, "/api/v1/apikeys", map[string]any{"name": "write " + when})
		if status != http.StatusOK && status != http.StatusCreated {
			t.Errorf("a business write %s: %d %s, want it to commit", when, status, body)
		}
	}
	closed := func(when string) {
		t.Helper()
		if got := seed.ready(); got == http.StatusOK {
			t.Errorf("readyz %s: %d, want non-200 refusal while closed", when, got)
		}
		status, _, body := seed.callOnce(t, http.MethodPost, "/api/v1/apikeys", map[string]any{"name": "write " + when})
		if status == http.StatusOK || status == http.StatusCreated {
			t.Errorf("a business write %s: %d %s, want refusal while closed", when, status, body)
		}
	}

	// The loop's first pass after the start: the restart check, then the
	// full pass that publishes this member's own manifest.
	servedEventually(t, "the restored seed's first material pass", 3*time.Minute, func() bool {
		return logged("cluster material restart requires full replication") || logged("cluster material restart scheduling restored")
	})
	serving("before the verdict")
	if logged(`caller=material_`) {
		t.Fatalf("the restored seed closed before its trust roots changed:\n%s", grepLog(t, seed.log, "caller="))
	}

	// Pure TOFU append on ssh-hostkeys.json must NOT close business (GWKS-1163).
	if err := os.WriteFile(hostKeys, []byte(`{"10.0.0.1:22":"SHA256:seed-host-1","10.0.0.2:22":"SHA256:seed-host-2"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(hostKeys, old, old); err != nil {
		t.Fatal(err)
	}
	serving("after pure ssh-hostkeys.json TOFU append")
	if logged(`caller=material_`) {
		t.Fatalf("pure ssh-hostkeys.json TOFU append closed the restored seed:\n%s", grepLog(t, seed.log, "caller="))
	}

	// Tamper with a trust root (malformed ssh-hostkeys.json) -> closes business
	// and stays closed until repaired.
	if err := os.WriteFile(hostKeys, []byte(`{"10.0.0.1:22":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(hostKeys, old, old); err != nil {
		t.Fatal(err)
	}
	servedEventually(t, "the verdict closing the restored seed", 8*time.Minute, func() bool {
		return logged("closed business admission invalidated") && seed.ready() != http.StatusOK
	})
	closed("after negative trust-root verdict")

	// Repair the trust root -> member automatically reopens without restart.
	if err := os.WriteFile(hostKeys, []byte(`{"10.0.0.1:22":"SHA256:seed-host-1","10.0.0.2:22":"SHA256:seed-host-2"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	servedEventually(t, "the restored seed automatically reopening after trust-root repair", 8*time.Minute, func() bool {
		return logged("single-member business admission reopened") && seed.ready() == http.StatusOK
	})
	serving("after automatic reopen")
	t.Logf("the restored seed's closes and reopens:\n%s", grepLog(t, seed.log, "closed business admission", "single-member business admission reopened", "republished after a verdict", "material outcome"))
}

// grepLog returns the lines of the log at path that contain any of texts.
func grepLog(t *testing.T, path string, texts ...string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		for _, text := range texts {
			if strings.Contains(line, text) {
				out = append(out, line)
				break
			}
		}
	}
	return strings.Join(out, "\n")
}
