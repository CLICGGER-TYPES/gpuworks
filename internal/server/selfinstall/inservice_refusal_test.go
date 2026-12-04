package selfinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// conversionRequired stands for the store's SQLiteConversionRequiredError,
// which this leaf package cannot name: what a build serving the replicated
// database returns for a SQLite main database.
type conversionRequired struct{ path, dir string }

func (e *conversionRequired) Error() string {
	return fmt.Sprintf("existing SQLite database %q must be converted before this server can start: run `gpuworks install --dir %s`", e.path, e.dir)
}

// refusingPolicy is the start policy of a build that cannot open SQLite,
// with a mapping that gives the refusal its code.
func refusingPolicy(h *harness) StartPolicy {
	return StartPolicy{
		RefuseSQLite: func(path string) error { return &conversionRequired{path: path, dir: h.layout.Dir} },
		ErrorCodes: func(err error) error {
			var required *conversionRequired
			if errors.As(err, &required) {
				return messages.WrapProductError("DATABASE_CONVERSION_REQUIRED", err.Error(), map[string]any{"install_dir": required.dir}, err)
			}
			return err
		},
	}
}

func (h *harness) guardWith(policy StartPolicy) (StartGuard, error) {
	return guardStartPolicy(h.layout, "v2.0.0", ModeSystemd, guardNow, Deps{LookupGroup: credentialGroupFixture}, policy)
}

// consoleUploadOverSQLite is a console upgrade staged on a SQLite single
// server: the old server ran on after the snapshot, so the database and its
// -wal hold transactions the snapshot does not.
func consoleUploadOverSQLite(t *testing.T) (*harness, InServiceUpgrade, map[string]string) {
	t.Helper()
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.prepareInServiceDatabase()
	up, err := h.installer.StageInService(t.Context(), "v1.0.0", openArchive(t, h.writeArchive("v2.0.0", []byte("enterprise binary"))), writeSnapshot("database at staging"), "admin")
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]string{
		"gpuworks.db":     "database after staging",
		"gpuworks.db-wal": "transactions after staging, not checkpointed",
		"gpuworks.db-shm": "index",
	}
	for name, body := range data {
		writeFile(t, filepath.Join(h.layout.DataDir, name), body, 0o600)
	}
	// The release changed what it restores: the key and server.yaml go
	// back to the snapshot's.
	writeFile(t, filepath.Join(h.layout.DataDir, "master.key"), "a key the new release wrote", 0o600)
	return h, up, data
}

func assertDatabase(t *testing.T, h *harness, data map[string]string) {
	t.Helper()
	for name, body := range data {
		if got := readFile(t, filepath.Join(h.layout.DataDir, name)); got != body {
			t.Fatalf("%s = %q, want it untouched (%q)", name, got, body)
		}
	}
}

// The first start of a release that cannot open the SQLite database rolls
// back at once: the database and its -wal and -shm byte for byte as they
// were, the key, server.yaml and the binary from the snapshot, the history
// with a rolled-back failure that carries the build's code, the marker
// gone, and the refusal returned with its code.
func TestGuardStartRollsBackARefusedDatabaseAtTheFirstStart(t *testing.T) {
	h, up, data := consoleUploadOverSQLite(t)
	guard, err := h.guardWith(refusingPolicy(h))
	var required *conversionRequired
	if !errors.As(err, &required) || !guard.RolledBack || guard.Hold || guard.Pending == nil || guard.Pending.Starts != 1 {
		t.Fatalf("guard = %+v, %v", guard, err)
	}
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != "DATABASE_CONVERSION_REQUIRED" {
		t.Fatalf("err = %v, want the build's code", err)
	}
	assertDatabase(t, h, data)
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q", got)
	}
	if got := readFile(t, filepath.Join(h.layout.DataDir, "master.key")); got != "old key" {
		t.Fatalf("master.key = %q", got)
	}
	if _, statErr := os.Stat(h.layout.PendingUpgradePath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("marker kept: %v", statErr)
	}
	entries := historyOf(t, h)
	if len(entries) != 1 || !entries[0].ConfirmedRollback() || entries[0].Backup != up.Backup ||
		!strings.HasPrefix(entries[0].Error, "DATABASE_CONVERSION_REQUIRED: ") || !strings.Contains(entries[0].Error, "install --dir "+h.layout.Dir) {
		t.Fatalf("history = %+v", entries)
	}
}

// Killed between the history and the binary, the next start rolls back
// again with the same result; the history may hold the entry twice.
func TestGuardStartRefusalRepeatsAfterACrashBeforeTheBinary(t *testing.T) {
	h, _, data := consoleUploadOverSQLite(t)
	crashAt(t, stepRefusalRecorded)
	guard, err := h.guardWith(refusingPolicy(h))
	if err == nil || guard.RolledBack || !guard.Hold {
		t.Fatalf("crashed guard = %+v, %v", guard, err)
	}
	if got := readFile(t, h.layout.Binary()); got != "enterprise binary" {
		t.Fatalf("binary after the crash = %q", got)
	}
	restoreCrash = nil
	guard, err = h.guardWith(refusingPolicy(h))
	if err == nil || !guard.RolledBack {
		t.Fatalf("guard = %+v, %v", guard, err)
	}
	assertDatabase(t, h, data)
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q", got)
	}
	if entries := historyOf(t, h); len(entries) != 2 || !entries[1].ConfirmedRollback() {
		t.Fatalf("history = %+v", entries)
	}
}

// A rollback that cannot restore (the snapshot was deleted) keeps the
// marker, holds the database closed and changes nothing; the next start
// tries again.
func TestGuardStartRefusalKeepsTheMarkerWhenTheRestoreFails(t *testing.T) {
	h, up, data := consoleUploadOverSQLite(t)
	if err := os.Remove(up.Backup); err != nil {
		t.Fatal(err)
	}
	guard, err := h.guardWith(refusingPolicy(h))
	if err == nil || guard.RolledBack || !guard.Hold {
		t.Fatalf("guard = %+v, %v", guard, err)
	}
	if _, statErr := os.Stat(h.layout.PendingUpgradePath()); statErr != nil {
		t.Fatalf("marker removed: %v", statErr)
	}
	assertDatabase(t, h, data)
	if got := readFile(t, h.layout.Binary()); got != "enterprise binary" {
		t.Fatalf("binary = %q", got)
	}
}

// The database path is the configured one, even outside the data directory.
func TestGuardStartRefusalReadsTheConfiguredDatabase(t *testing.T) {
	h, _, _ := consoleUploadOverSQLite(t)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(filepath.Join(h.layout.DataDir, "gpuworks.db"+suffix))
	}
	elsewhere := filepath.Join(t.TempDir(), "main.db")
	writeFile(t, elsewhere, "database elsewhere", 0o600)
	policy := refusingPolicy(h)
	policy.DBPath = elsewhere
	guard, err := h.guardWith(policy)
	var required *conversionRequired
	if !errors.As(err, &required) || required.path != elsewhere || !guard.RolledBack {
		t.Fatalf("guard = %+v, %v", guard, err)
	}
}

// No rollback without a SQLite database at the configured path (a replica
// only), for a cluster member, or for a build that opens SQLite (the
// community build): the guard counts the start as it always did.
func TestGuardStartRefusalOnlyForARefusedDatabase(t *testing.T) {
	cases := map[string]func(h *harness) StartPolicy{
		"replica only": func(h *harness) StartPolicy {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				_ = os.Remove(filepath.Join(h.layout.DataDir, "gpuworks.db"+suffix))
			}
			writeReplica(t, h.layout, replicaFixture)
			return refusingPolicy(h)
		},
		"cluster member": func(h *harness) StartPolicy {
			writeFile(t, filepath.Join(h.layout.DataDir, "cluster-enrollment", "config.json"), "{}", 0o600)
			return refusingPolicy(h)
		},
		"community build": func(*harness) StartPolicy { return StartPolicy{} },
	}
	for name, policy := range cases {
		t.Run(name, func(t *testing.T) {
			h, _, _ := consoleUploadOverSQLite(t)
			guard, err := h.guardWith(policy(h))
			if err != nil || guard.RolledBack || guard.Pending == nil || guard.Pending.Starts != 1 {
				t.Fatalf("guard = %+v, %v", guard, err)
			}
			if got := readFile(t, h.layout.Binary()); got != "enterprise binary" {
				t.Fatalf("binary = %q", got)
			}
		})
	}
}

// After a console upgrade used up its starts, the install of the new
// archive converts the database: it removes the marker when it records its
// snapshot, so the next start does not restore the SQLite snapshot beside
// the converted database.
func TestInstallAfterAnExhaustedConsoleUpgradeLeavesNothingToRollBack(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	marker := `{"from":"v0.9.0","to":"v1.0.0","backup":"/b/v0.9.0.tar.gz","started_at":"2026-01-01T00:00:00Z","starts":4}` + "\n"
	writeFile(t, h.layout.PendingUpgradePath(), marker, 0o600)
	h.mustInstall(req)
	guard, err := guardStartPolicy(h.layout, "v1.0.0", ModeSystemd, guardNow, Deps{LookupGroup: credentialGroupFixture}, StartPolicy{})
	if err != nil || guard.RolledBack || guard.Pending != nil {
		t.Fatalf("guard after install = %+v, %v", guard, err)
	}
}
