package selfinstall

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// stepRefusalRecorded is the crash point after a refused start recorded its
// rollback and before the binary goes back.
const stepRefusalRecorded = "refusal-recorded"

// StartPolicy is what a build tells the start guard about itself. The zero
// value is the community build's: it opens a SQLite main database, and its
// errors carry no code of the build's.
type StartPolicy struct {
	// DBPath is the main database the server opens (the configuration's
	// db path); empty is gpuworks.db in the data directory.
	DBPath string
	// RefuseSQLite is set by a build that cannot open a SQLite main
	// database (one serving the replicated database): the error its start
	// returns for the SQLite database at path. It decides the rollback of a
	// console upgrade to such a build (docs/adr/0093 amendment R3).
	RefuseSQLite func(path string) error
	// ErrorCodes is the build's error-code mapping (cli.Options.ErrorCodes),
	// for the install history.
	ErrorCodes func(error) error
	// Counted means this start was already counted in the marker before
	// the server read its configuration (CountStartEarly): the guard does
	// not count it again.
	Counted bool
}

// refusesDatabase is the error this build's start returns for the main
// database, when the build refuses it: a SQLite database at the configured
// path, of an installation that is not a cluster member, under a build that
// cannot open SQLite. nil means the start goes on.
func (i *Installer) refusesDatabase(policy StartPolicy) (error, error) {
	if policy.RefuseSQLite == nil {
		return nil, nil
	}
	path := policy.DBPath
	if path == "" {
		path = filepath.Join(i.layout.DataDir, "gpuworks.db")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	member, err := ClusterMember(i.layout.DataDir)
	if err != nil {
		return nil, err
	}
	if member {
		return nil, nil
	}
	return policy.RefuseSQLite(path), nil
}

// rollBackRefusedStart puts the previous release back at the first start of
// a console upgrade whose release refuses the database, without waiting for
// it to use up its starts: this build never opened the database, and a
// later start would refuse it the same way. The database and its -wal and
// -shm stay as they are, since they are newer than the snapshot's copy
// (the previous server ran on them after staging, and its last
// transactions may be only in the -wal). The master key and server.yaml come
// back from the snapshot, then the history records the refusal, and the
// binary goes back last; a start interrupted between the two rolls back
// again. When the restore fails the marker stays and the database is not
// opened; the next start tries again.
func (i *Installer) rollBackRefusedStart(pending *PendingUpgrade, mode string, now time.Time, refusal error) (StartGuard, error) {
	coded := i.coded(refusal)
	entry := HistoryEntry{
		Attempt: pending.Attempt, RolledBack: true, Action: ActionUpgrade, Result: "failed", ReleaseID: pending.To,
		PreviousReleaseID: pending.From, Backup: pending.Backup, Mode: mode, By: pending.By, At: stampNow(now),
		Error: i.historyError(refusal),
	}
	err := i.restoreAroundDatabase(pending.Backup, func() {
		_ = AppendHistory(i.layout.HistoryPath(), entry, 0o600)
	})
	if err != nil {
		return StartGuard{Pending: pending, Hold: true}, fmt.Errorf("%w; rolling the upgrade to %s back to %s failed: %w", coded, pending.To, pending.From, err)
	}
	if err := os.Remove(i.layout.PendingUpgradePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return StartGuard{Pending: pending, Hold: true}, fmt.Errorf("%w; %s is restored, but its marker could not be removed: %w", coded, pending.From, err)
	}
	return StartGuard{Pending: pending, RolledBack: true}, coded
}

// restoreAroundDatabase restores the master key, server.yaml, the database
// helper (when the snapshot holds one) and the binary from the snapshot at
// path, and nothing of the database. beforeBinary runs once the others are
// back, before the binary.
func (i *Installer) restoreAroundDatabase(path string, beforeBinary func()) error {
	policy, err := i.sensitiveFilePolicy()
	if err != nil {
		return err
	}
	reader, closeArchive, err := openBackup(path, policy)
	if err != nil {
		return err
	}
	defer closeArchive()
	var binaryTemp string
	defer func() {
		if binaryTemp != "" {
			_ = os.Remove(binaryTemp)
		}
	}()
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		name := filepath.Clean(header.Name)
		if header.Typeflag != tar.TypeReg || (name != backupDataPrefix+"master.key" && name != serverconfig.FileName && name != helperArchivePath() && name != binaryPath()) {
			continue
		}
		target, err := restoreTarget(i.layout, name)
		if err != nil {
			return err
		}
		tmp, err := writeRestoredTemp(reader, target, restoredMode(header, target, policy, false), policy, false)
		if err != nil {
			return err
		}
		if name == binaryPath() {
			if binaryTemp != "" {
				_ = os.Remove(binaryTemp)
			}
			binaryTemp = tmp
			continue
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if binaryTemp == "" {
		return fmt.Errorf("%s holds no binary to go back to", path)
	}
	beforeBinary()
	if err := crashPoint(stepRefusalRecorded); err != nil {
		return err
	}
	if err := os.Rename(binaryTemp, i.layout.Binary()); err != nil {
		return err
	}
	binaryTemp = ""
	return nil
}
