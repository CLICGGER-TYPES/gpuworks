package selfinstall

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/filelock"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// The replicated database of a single member, as the database process leaves
// it once stopped: Raft metadata, the member's identity, a closed segment and
// a snapshot, plus the lock files the server and the helper keep beside it.
var replicaFixture = map[string]string{
	"metadata1":                         "metadata one",
	"info.yaml":                         "ID: 7\nAddress: 127.0.0.1:9001\nRole: 0\n",
	"cluster.yaml":                      "- ID: 7\n  Address: 127.0.0.1:9001\n  Role: 0\n",
	"0000000000000001-0000000000000004": "closed segment",
	"snapshot-1-4-1000":                 "raft snapshot",
	"snapshot-1-4-1000.meta":            "raft snapshot meta",
	"open-1":                            "open segment",
}

func replicaDir(layout Layout) string { return filepath.Join(layout.DataDir, "gpuworks.db.dqlite") }

// writeReplica replaces the data directory's database with a stopped
// single-member replica holding files.
func writeReplica(t *testing.T, layout Layout, files map[string]string) {
	t.Helper()
	dir := replicaDir(layout)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		writeFile(t, filepath.Join(dir, name), body, 0o600)
	}
	for _, lock := range []string{"gpuworks.db.runtime.lock", "gpuworks.db.dqlite.helper.lock"} {
		path := filepath.Join(layout.DataDir, lock)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			writeFile(t, path, "", 0o600)
		}
	}
}

// replicaOnly turns an installation into a single member on the replicated
// database: no SQLite file, a replica directory instead.
func (h *harness) replicaOnly() {
	h.t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(filepath.Join(h.layout.DataDir, "gpuworks.db") + suffix)
	}
	writeReplica(h.t, h.layout, replicaFixture)
}

// readReplica returns the replica directory's files by their path inside it.
func readReplica(t *testing.T, layout Layout) map[string]string {
	t.Helper()
	files := map[string]string{}
	root := replicaDir(layout)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files[rel] = readFile(t, path)
		return nil
	})
	if err != nil {
		t.Fatalf("read replica: %v", err)
	}
	return files
}

func sameFiles(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for name, body := range a {
		if other, ok := b[name]; !ok || other != body {
			return false
		}
	}
	return true
}

// archiveOrder lists every member of an archive, directories included, in the
// order they were written.
func archiveOrder(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(gz)
	var names []string
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
}

// GWKS-606: on a single member the database is the replica directory. A
// failed upgrade has to bring back the replica as it was before the new
// version migrated it, and must not leave a SQLite file beside it.
func TestUpgradeRollbackRestoresTheReplica(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.replicaOnly()
	before := readReplica(t, h.layout)
	h.useSite("v2.0.0", []byte("new binary"))
	h.deps.Health = func(context.Context, string) (string, error) { return "", errors.New("connection refused") }
	h.installer = New(h.layout, h.deps, h.io)
	// The new version starts once, migrates the replica and leaves a stray
	// SQLite file, then never answers.
	h.run.on = func(cmd Command) {
		if cmd.String() == "sudo systemctl restart gpuworks" && readFile(t, h.layout.Binary()) == "new binary" {
			writeFile(t, filepath.Join(replicaDir(h.layout), "0000000000000005-0000000000000009"), "migrated segment", 0o600)
			writeFile(t, filepath.Join(replicaDir(h.layout), "metadata1"), "migrated metadata", 0o600)
			writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "stray", 0o600)
		}
	}

	report, err := h.installer.Upgrade(context.Background(), h.upgradeReq())
	if err == nil || !report.RolledBack {
		t.Fatalf("upgrade = %+v, %v", report, err)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q", got)
	}
	if got := readReplica(t, h.layout); !sameFiles(got, before) {
		t.Fatalf("the replica was not restored:\n got  %v\n want %v", got, before)
	}
	if _, err := os.Stat(filepath.Join(h.layout.DataDir, "gpuworks.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the rollback left a SQLite file beside the replica")
	}
	if info, err := os.Stat(replicaDir(h.layout)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("replica directory = %v, %v; want owner-only", info, err)
	}
	for _, leftover := range []string{".gpuworks.db.dqlite.restore", ".gpuworks.db.dqlite.replaced", RestorePendingFile} {
		if _, err := os.Lstat(filepath.Join(h.layout.DataDir, leftover)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived the rollback", leftover)
		}
	}
	// The service is stopped before the snapshot goes back: an unhealthy new
	// server still holds the database.
	if !h.run.ranInOrder("sudo systemctl restart gpuworks", "sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the rollback did not stop the new version first: %v", h.run.executed())
	}
}

// The snapshot takes the replica as one unit, data first and the binary
// last, and leaves the lock files out.
func TestSnapshotArchivesTheReplicaBeforeTheBinary(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.replicaOnly()
	path, err := h.installer.createBackup(context.Background(), "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	names := archiveOrder(t, path)
	var replica []string
	for name := range replicaFixture {
		replica = append(replica, "data/gpuworks.db.dqlite/"+name)
	}
	sort.Strings(replica)
	want := append([]string{"data/gpuworks.db.dqlite/"}, replica...)
	want = append(want, "data/master.key", "server.yaml", "bin/gpuworks")
	if strings.Join(names, "\n") != strings.Join(want, "\n") {
		t.Fatalf("members:\n%s\nwant:\n%s", strings.Join(names, "\n"), strings.Join(want, "\n"))
	}
	members := readArchive(t, path)
	for name, body := range replicaFixture {
		if members["data/gpuworks.db.dqlite/"+name] != body {
			t.Fatalf("%s = %q", name, members["data/gpuworks.db.dqlite/"+name])
		}
	}
}

// A link or a special file inside the replica is not the database: the
// snapshot is refused and no archive is left.
func TestSnapshotRefusesALinkInTheReplica(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.replicaOnly()
	if err := os.Symlink("/etc/passwd", filepath.Join(replicaDir(h.layout), "metadata2")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.installer.createBackup(context.Background(), "v1.0.0"); err == nil || !strings.Contains(err.Error(), "not a regular file or directory") {
		t.Fatalf("err = %v", err)
	}
	if names := snapshotsIfAny(t, h.layout.BackupsDir); len(names) != 0 {
		t.Fatalf("a refused snapshot left %v", names)
	}
}

// The copy is cold only while nothing holds the database: the server's
// runtime lease and the database process's lock are both taken, without
// creating either file. A holder that lets go within the wait is waited for;
// one that keeps holding refuses the snapshot.
func TestSnapshotOfTheReplicaWaitsForItsLocks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lock      string
		releaseAt int // sleeps after which the holder lets go; 0 never
		wantErr   bool
	}{
		{"server holds it", runtimeLockName, 0, true},
		{"database process holds it", helperLockName, 0, true},
		{"database process lets go after 5s", helperLockName, 25, false},
		{"database process lets go after 11s", helperLockName, 55, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, t.TempDir())
			h.writeExistingInstall("v1.0.0")
			h.replicaOnly()
			release, err := filelock.Acquire(filepath.Join(h.layout.DataDir, tc.lock))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			sleeps := 0
			h.deps.Sleep = func(context.Context, time.Duration) {
				sleeps++
				if sleeps == tc.releaseAt {
					_ = release()
				}
			}
			h.installer = New(h.layout, h.deps, h.io)
			_, err = h.installer.createBackup(context.Background(), "v1.0.0")
			if tc.wantErr != (err != nil) || (err != nil && !errors.Is(err, ErrReplicaInUse)) {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

// A replica without its lock files has nothing proving it stopped; the
// snapshot neither copies it nor creates the files.
func TestSnapshotRefusesAReplicaWithoutItsLockFile(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.replicaOnly()
	lock := filepath.Join(h.layout.DataDir, helperLockName)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := h.installer.createBackup(context.Background(), "v1.0.0"); !errors.Is(err, ErrReplicaInUse) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the snapshot created the database process's lock file")
	}
}

// replicaRollbackFixture is an installation whose snapshot holds the replica
// and whose live state is the failed new version's: a migrated replica, a
// stray SQLite file, the new binary.
func replicaRollbackFixture(t *testing.T) (*harness, string, map[string]string) {
	t.Helper()
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.replicaOnly()
	before := readReplica(t, h.layout)
	archive, err := h.installer.createBackup(context.Background(), "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(replicaDir(h.layout), "metadata1"), "migrated metadata", 0o600)
	writeFile(t, filepath.Join(replicaDir(h.layout), "0000000000000005-0000000000000009"), "migrated segment", 0o600)
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "stray", 0o600)
	writeFile(t, h.layout.Binary(), "new binary", 0o755)
	return h, archive, before
}

// replicaServiceOwnedRollbackFixture is replicaRollbackFixture laid out as a
// service-owned direct server.yaml installation (no server-config/ symlink),
// modeling installations where the service account owns <dir> and can finish
// an interrupted root restore including replacing the binary (ADR 0108
// decision 7).
func replicaServiceOwnedRollbackFixture(t *testing.T) (*harness, string, map[string]string) {
	t.Helper()
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	cfgBytes, err := os.ReadFile(h.layout.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(serverconfig.Path(h.layout.Dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(h.layout.sharedConfigDir()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, serverconfig.Path(h.layout.Dir), string(cfgBytes), 0o664)
	h.replicaOnly()
	before := readReplica(t, h.layout)
	archive, err := h.installer.createBackup(context.Background(), "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(replicaDir(h.layout), "metadata1"), "migrated metadata", 0o600)
	writeFile(t, filepath.Join(replicaDir(h.layout), "0000000000000005-0000000000000009"), "migrated segment", 0o600)
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "stray", 0o600)
	writeFile(t, h.layout.Binary(), "new binary", 0o755)
	return h, archive, before
}

// assertRestored checks the state a completed restore of the replica leaves.
func assertRestored(t *testing.T, h *harness, before map[string]string) {
	t.Helper()
	if got := readReplica(t, h.layout); !sameFiles(got, before) {
		t.Fatalf("replica = %v, want %v", got, before)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q", got)
	}
	for _, gone := range []string{"gpuworks.db", replicaRestoreName, replicaReplacedName, RestorePendingFile} {
		if _, err := os.Lstat(filepath.Join(h.layout.DataDir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is left after the restore", gone)
		}
	}
}

func crashAt(t *testing.T, step string) {
	t.Helper()
	restoreCrash = func(at string) error {
		if at == step {
			return errors.New("killed at " + at)
		}
		return nil
	}
	t.Cleanup(func() { restoreCrash = nil })
}

// A restore of the replica is journaled before anything changes and can be
// killed after any step: running it again from the journal ends exactly where
// an uninterrupted restore ends, and until then the journal keeps the store
// closed.
func TestReplicaRestoreFinishesAfterAnInterruption(t *testing.T) {
	for _, step := range []string{stepJournal, stepExtracted, stepAside, stepSwapped, stepData, stepBinary, stepCleaned} {
		t.Run(step, func(t *testing.T) {
			h, archive, before := replicaRollbackFixture(t)
			crashAt(t, step)
			if err := h.installer.restoreBackup(archive); err == nil || !strings.Contains(err.Error(), "killed at "+step) {
				t.Fatalf("restore err = %v, want injected crash at %s", err, step)
			}
			journal, err := readRestoreJournal(h.layout.DataDir)
			if err != nil || journal == nil || journal.Archive != archive || journal.Kind != restoreJournalKind {
				t.Fatalf("journal after a crash at %s = %+v, %v", step, journal, err)
			}
			if step != stepBinary && step != stepCleaned && readFile(t, h.layout.Binary()) != "new binary" {
				t.Fatalf("the binary went back before the data")
			}
			restoreCrash = nil
			if err := h.installer.restoreBackup(archive); err != nil {
				t.Fatalf("finish the restore: %v", err)
			}
			assertRestored(t, h, before)
		})
	}
}

// TestReplicaRestoreLayoutOwnershipBoundaries verifies replica restore behavior
// without requiring root across: (1) a service-owned direct server.yaml tree,
// (2) a root-owned isolated server-config/ tree, and (3) a tampered hybrid tree
// where <dir> is owned by an unprivileged account while server-config/ exists.
func TestReplicaRestoreLayoutOwnershipBoundaries(t *testing.T) {
	const unprivilegedUID = 65534
	t.Run("service-owned-direct-config-finishes", func(t *testing.T) {
		for _, step := range []string{stepJournal, stepExtracted, stepSwapped, stepData} {
			t.Run(step, func(t *testing.T) {
				h, archive, before := replicaServiceOwnedRollbackFixture(t)
				fakeOwner(t, h.layout.Dir, unprivilegedUID, always)
				crashAt(t, step)
				if err := h.installer.restoreBackup(archive); err == nil || !strings.Contains(err.Error(), "killed at "+step) {
					t.Fatalf("restore err = %v, want injected crash at %s", err, step)
				}
				journal, err := readRestoreJournal(h.layout.DataDir)
				if err != nil || journal == nil || journal.Archive != archive {
					t.Fatalf("journal after crash at %s = %+v, %v", step, journal, err)
				}
				restoreCrash = nil
				if err := h.installer.restoreBackup(archive); err != nil {
					t.Fatalf("finish restore: %v", err)
				}
				assertRestored(t, h, before)
			})
		}
	})

	t.Run("untrusted-owner-with-isolated-config-refused-before-journal", func(t *testing.T) {
		h, archive, _ := replicaRollbackFixture(t)
		fakeOwner(t, h.layout.Dir, unprivilegedUID, always)
		err := h.installer.restoreBackup(archive)
		if err == nil || !strings.Contains(err.Error(), "must remain a trusted non-writable directory") {
			t.Fatalf("restore err = %v, want trusted-directory refusal", err)
		}
		if journal, jErr := readRestoreJournal(h.layout.DataDir); jErr != nil || journal != nil {
			t.Fatalf("refused restore wrote journal: %+v, %v", journal, jErr)
		}
	})
}

// docs/adr/0108 decision 6: a snapshot without the replica is restored as
// before, without a journal, at every point. The binary it puts back may be
// a release that does not know journals and would never start beside one.
func TestSQLiteRestoreNeverLeavesAJournal(t *testing.T) {
	for _, step := range []string{stepJournal, stepData, stepBinary} {
		t.Run(step, func(t *testing.T) {
			h := newHarness(t, t.TempDir())
			h.writeExistingInstall("v1.0.0")
			archive, err := h.installer.createBackup(context.Background(), "v1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "migrated database", 0o600)
			writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db-wal"), "newer wal", 0o600)
			writeFile(t, h.layout.Binary(), "new binary", 0o755)
			journaled := false
			restoreCrash = func(at string) error {
				if _, err := os.Lstat(filepath.Join(h.layout.DataDir, RestorePendingFile)); err == nil {
					journaled = true
				}
				if at == step {
					return errors.New("killed at " + at)
				}
				return nil
			}
			t.Cleanup(func() { restoreCrash = nil })
			_ = h.installer.restoreBackup(archive)
			if journaled {
				t.Fatal("a SQLite restore wrote a journal")
			}
			if _, err := os.Lstat(filepath.Join(h.layout.DataDir, RestorePendingFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a SQLite restore left a journal")
			}
			restoreCrash = nil
			if err := h.installer.restoreBackup(archive); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db")); got != "old database" {
				t.Fatalf("database = %q", got)
			}
			if _, err := os.Stat(filepath.Join(h.layout.DataDir, "gpuworks.db-wal")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the newer write-ahead log survived")
			}
			if got := readFile(t, h.layout.Binary()); got != "old binary" {
				t.Fatalf("binary = %q", got)
			}
		})
	}
}

// A marker this package did not write is another restore half done: it is
// refused before anything changes and never rewritten.
func TestRestoreRefusesAForeignMarker(t *testing.T) {
	for name, body := range map[string]string{
		"empty":           "",
		"not json":        "restore in progress",
		"another kind":    `{"kind":"cluster-restore","archive":"/backups/x.tar.gz"}`,
		"another archive": `{"kind":"upgrade-snapshot","archive":"/elsewhere.tar.gz"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, archive, _ := replicaRollbackFixture(t)
			marker := filepath.Join(h.layout.DataDir, RestorePendingFile)
			writeFile(t, marker, body, 0o600)
			var foreign *ForeignRestoreError
			if err := h.installer.restoreBackup(archive); !errors.As(err, &foreign) {
				t.Fatalf("err = %v", err)
			}
			if got := readFile(t, marker); got != body {
				t.Fatalf("the marker was rewritten: %q", got)
			}
			if got := readFile(t, h.layout.Binary()); got != "new binary" {
				t.Fatalf("binary = %q; nothing may change", got)
			}
			if _, err := os.Lstat(filepath.Join(h.layout.DataDir, replicaRestoreName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("a refused restore staged the replica")
			}
		})
	}
}

// Without room for a second replica, the replaced one goes first; the
// journal keeps the store closed while there is none.
func TestReplicaRestoreWithoutRoomForTwoCopies(t *testing.T) {
	h, archive, before := replicaRollbackFixture(t)
	h.freeBytes = 1
	h.installer = New(h.layout, h.deps, h.io)
	crashAt(t, stepExtracted)
	if err := h.installer.restoreBackup(archive); err == nil {
		t.Fatal("no crash")
	}
	if _, err := os.Lstat(replicaDir(h.layout)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the replaced replica was not removed before the extraction")
	}
	restoreCrash = nil
	if err := h.installer.restoreBackup(archive); err != nil {
		t.Fatal(err)
	}
	assertRestored(t, h, before)
}

// An interrupted rollback leaves the service stopped with the journal in
// place; `upgrade` finishes that restore, hands the tree back and starts the
// service, and installs nothing.
func TestUpgradeFinishesAnInterruptedRestoreFirst(t *testing.T) {
	h, archive, before := replicaRollbackFixture(t)
	crashAt(t, stepSwapped)
	if err := h.installer.restoreBackup(archive); err == nil {
		t.Fatal("no crash")
	}
	restoreCrash = nil
	h.useSite("v2.0.0", []byte("new binary"))
	report, err := h.installer.Upgrade(context.Background(), h.upgradeReq())
	if err != nil || report.FinishedRestore != archive {
		t.Fatalf("report = %+v, %v", report, err)
	}
	assertRestored(t, h, before)
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo chown -R "+DefaultServiceUser+":"+DefaultServiceUser+" "+h.layout.DataDir, "sudo chown -h 0:0 "+h.layout.Dir, "sudo chown -h 0:0 "+h.layout.Binary(), "sudo systemctl restart gpuworks") {
		t.Fatalf("commands = %v", h.run.executed())
	}
	if got := len(snapshotsIfAny(t, h.layout.BackupsDir)); got != 1 {
		t.Fatalf("snapshots = %d; finishing a restore takes none", got)
	}
}

// The snapshot has to fit before the service is stopped; the replica counts.
func TestUpgradeRefusesWhenTheReplicaSnapshotDoesNotFit(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.replicaOnly()
	h.useSite("v2.0.0", []byte("new binary"))
	// The key, config and binary fit; the replica does not.
	var others uint64
	for _, path := range []string{filepath.Join(h.layout.DataDir, "master.key"), h.layout.ConfigPath(), h.layout.Binary()} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		others += uint64(info.Size())
	}
	h.freeBytes = others + 1
	h.installer = New(h.layout, h.deps, h.io)
	_, err := h.installer.Upgrade(context.Background(), h.upgradeReq())
	if err == nil || !strings.Contains(err.Error(), "pre-upgrade snapshot needs") {
		t.Fatalf("err = %v", err)
	}
	if h.run.ran("sudo systemctl stop") {
		t.Fatalf("the service was stopped for an upgrade that could not snapshot: %v", h.run.executed())
	}
}

// When the new version cannot be stopped, nothing is put back under it and
// nothing is started.
func TestUpgradeRollbackDoesNotRestoreUnderARunningServer(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.replicaOnly()
	h.useSite("v2.0.0", []byte("new binary"))
	h.deps.Health = func(context.Context, string) (string, error) { return "", errors.New("connection refused") }
	h.installer = New(h.layout, h.deps, h.io)
	stops := 0
	h.run.on = func(cmd Command) {
		if cmd.String() == "sudo systemctl stop gpuworks" {
			stops++
			if stops == 2 {
				h.run.fail["sudo systemctl stop gpuworks"] = errors.New("unit is stuck")
			}
		}
	}
	// The fail map is read under the runner's lock after on returns.
	report, err := h.installer.Upgrade(context.Background(), h.upgradeReq())
	if err == nil || report.RolledBack {
		t.Fatalf("report = %+v, %v", report, err)
	}
	if got := readFile(t, h.layout.Binary()); got != "new binary" {
		t.Fatalf("binary = %q; nothing may be restored under a running server", got)
	}
	if got := countCommands(h, "sudo systemctl restart gpuworks"); got != 1 {
		t.Fatalf("restarts = %d; the old version may not be started over the new one", got)
	}
}

// Killed after the journal is written but before it has its name, a restore
// leaves no journal at all, so nothing reads as someone else's restore and
// the next run starts over.
func TestReplicaRestoreKilledWhileWritingTheJournal(t *testing.T) {
	h, archive, before := replicaRollbackFixture(t)
	crashAt(t, stepJournalWritten)
	if err := h.installer.restoreBackup(archive); err == nil {
		t.Fatal("no crash")
	}
	if _, err := os.Lstat(filepath.Join(h.layout.DataDir, RestorePendingFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a journal is left after a crash before it was complete: %v", err)
	}
	// What a killed process would leave: the temporary journal.
	writeFile(t, filepath.Join(h.layout.DataDir, RestorePendingFile+".new"), `{"kind":"upgrade-`, 0o600)
	restoreCrash = nil
	if err := h.installer.restoreBackup(archive); err != nil {
		t.Fatal(err)
	}
	assertRestored(t, h, before)
	if _, err := os.Lstat(filepath.Join(h.layout.DataDir, RestorePendingFile+".new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the temporary journal is left behind")
	}
}

// A marker that appears between looking for one and writing ours is not
// replaced: the restore is refused and the marker is left as it was.
func TestReplicaRestoreDoesNotReplaceAMarkerThatAppears(t *testing.T) {
	h, archive, _ := replicaRollbackFixture(t)
	marker := filepath.Join(h.layout.DataDir, RestorePendingFile)
	restoreCrash = func(at string) error {
		if at == stepJournalWritten {
			writeFile(t, marker, "", 0o600)
		}
		return nil
	}
	t.Cleanup(func() { restoreCrash = nil })
	var foreign *ForeignRestoreError
	if err := h.installer.restoreBackup(archive); !errors.As(err, &foreign) {
		t.Fatalf("err = %v", err)
	}
	if got := readFile(t, marker); got != "" {
		t.Fatalf("the marker was replaced: %q", got)
	}
	if got := readFile(t, h.layout.Binary()); got != "new binary" {
		t.Fatalf("binary = %q; nothing may change", got)
	}
}
