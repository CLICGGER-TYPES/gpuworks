package selfinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	osuser "os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// In-service upgrade (ADR 0040): the console asks the running server to
// upgrade itself. A process cannot stop and back itself up the way
// `gpuworks upgrade` stops the service, so the order changes but the pieces
// do not: the archive is staged and checked like --archive, the snapshot uses
// the backup format the CLI writes (with a live copy of the database in place
// of the stopped files), and the binary is swapped by rename. The server then
// exits for its service manager to start the new binary. That start counts
// itself against a marker; once the new version answers it confirms the
// upgrade, and when it has failed to come up maxUpgradeStarts times the next
// start restores the snapshot and the previous binary instead.

const (
	pendingUpgradeFile = "upgrade-pending.json"
	// maxUpgradeStarts is how many starts the new binary gets. With the unit's
	// RestartSec=3 they fit well inside systemd's default start limit (5 in
	// 10s is never reached), so the restored binary still gets started.
	maxUpgradeStarts = 3
	// maxUploadedArchiveBytes bounds an archive staged for an in-service
	// upgrade; a release archive is about 40 MiB.
	maxUploadedArchiveBytes = 512 << 20

	// ConsoleUpgradeProtocolCommand is the subcommand a release answers with
	// the console upgrade protocol it speaks: counting its starts against the
	// marker, confirming itself and rolling back. A release from before
	// console upgrades does not know it and exits non-zero.
	ConsoleUpgradeProtocolCommand = "console-upgrade-protocol"
	// ConsoleUpgradeProtocol is the protocol this build speaks. Protocol 2
	// adds copying the replicated database into the snapshot at the first
	// start (docs/adr/0108 decision 5); protocol 3 the start preflight
	// (StartPreflightEnv, docs/adr/0040 amendment 2026-12-09).
	ConsoleUpgradeProtocol = 3
	// consoleProtocolSQLite and ConsoleProtocolReplica are what a release must
	// speak to be installed from the console over each kind of database.
	// ConsoleProtocolReplica is also the floor a clustered build's upgrade
	// precheck holds a target to: the protocols after it add steps that only
	// a single-node console upgrade takes (the start preflight), so a target
	// that answers ConsoleProtocolReplica takes part in a cluster upgrade as
	// it did before them (docs/adr/0040 amendment 2026-12-09).
	consoleProtocolSQLite  = 1
	ConsoleProtocolReplica = 2
)

// ConsoleProtocolError is a release that cannot be installed from the
// console over this database: it predates console upgrades, or it does not
// complete the snapshot of a replicated database at its first start. Nothing
// was changed; `gpuworks upgrade --archive` on the host installs it.
type ConsoleProtocolError struct {
	Release  string
	Required int
}

func (e *ConsoleProtocolError) Error() string {
	if e.Required <= consoleProtocolSQLite {
		return fmt.Sprintf("release %s cannot be installed from the console: it predates console upgrades and could not "+
			"confirm or roll back its own start; run `gpuworks upgrade --archive <file>` on the server host", e.Release)
	}
	return fmt.Sprintf("release %s cannot be installed from the console: it speaks console upgrade protocol below %d and could not "+
		"snapshot the replicated database before its first start; run `gpuworks upgrade --archive <file>` on the server host", e.Release, e.Required)
}

// InServiceDatabase is the running server's database as staging sees it.
type InServiceDatabase struct {
	// Snapshot writes a consistent copy of a SQLite database to dest.
	Snapshot func(dest string) error
	// Replicated is a single member on the replicated database. It cannot be
	// copied while it runs: the new release's first start copies it before
	// opening it, and Snapshot is not called.
	Replicated bool
	// ReleaseGuard refuses the archive's release, named by its id and the
	// build time its binary reports, when the running database is too new
	// for it (ADR 0094 decision 7.4), before anything is backed up; nil
	// allows every release.
	ReleaseGuard func(release, builtAt string) error
}

// ErrAlreadyAtRelease is an archive holding the release that is running.
var ErrAlreadyAtRelease = errors.New("the archive holds the release this server already runs")

// ArchiveError is an archive that cannot be installed: not a release archive,
// built for another platform, or a local build without a release id.
type ArchiveError struct{ Err error }

func (e *ArchiveError) Error() string { return e.Err.Error() }
func (e *ArchiveError) Unwrap() error { return e.Err }

// PendingUpgrade is the marker an in-service upgrade leaves for the starts
// that follow it.
type PendingUpgrade struct {
	Attempt   string `json:"attempt,omitempty"`
	From      string `json:"from"`
	To        string `json:"to"`
	Backup    string `json:"backup"`
	By        string `json:"by,omitempty"`
	StartedAt string `json:"started_at"`
	// Starts counts the starts of the new binary so far.
	Starts int `json:"starts"`
	// ReplicaPending means the snapshot does not hold the replicated database
	// yet: the new release's first start copies it before opening it. It is
	// not derivable without decompressing the snapshot at every start.
	ReplicaPending bool `json:"replica_pending,omitempty"`
	// DataDir is the installation's data directory, for the start count that
	// runs before the new release reads its configuration (CountStartEarly):
	// the data directory is set there, and the rollback restores into it.
	// Empty in a marker from a release before that count.
	DataDir string `json:"data_dir,omitempty"`
}

// ConfirmedRollback recognizes today's explicit result and the exact success
// record emitted by older startup guards after they restored the snapshot.
func (e HistoryEntry) ConfirmedRollback() bool {
	return e.Action == ActionUpgrade && e.Result == "failed" && (e.RolledBack ||
		e.Error == fmt.Sprintf("%s did not come up after %d starts", e.ReleaseID, maxUpgradeStarts))
}

// PendingUpgradePath is where the marker lives.
func (l Layout) PendingUpgradePath() string { return filepath.Join(l.TmpDir(), pendingUpgradeFile) }

// InServiceUpgrade describes a staged upgrade waiting for the restart.
type InServiceUpgrade struct {
	From    string
	To      string
	Commit  string
	BuiltAt string
	Backup  string
}

// StageInService prepares the running server's next start to be release in
// archive: it stages and checks the binary, snapshots the installation
// (snapshotDB writes a consistent copy of the live database to the path it is
// given), leaves the marker and swaps the binary. The caller restarts the
// process afterwards. Nothing is changed when an error is returned.
func (i *Installer) StageInService(ctx context.Context, from string, archive io.Reader, snapshotDB func(dest string) error, by string) (InServiceUpgrade, error) {
	return i.StageSelectedInService(ctx, from, archive, InServiceDatabase{Snapshot: snapshotDB}, by, "", "")
}

// StageSelectedInService is StageInService for the release the console
// selected (expected), over the database db describes.
func (i *Installer) StageSelectedInService(ctx context.Context, from string, archive io.Reader, db InServiceDatabase, by, expected, attempt string) (InServiceUpgrade, error) {
	unlock, err := i.lockUpgrade(ctx)
	if err != nil {
		return InServiceUpgrade{}, err
	}
	defer unlock()
	if _, err := os.Stat(i.layout.PendingUpgradePath()); err == nil {
		return InServiceUpgrade{}, errors.New("an upgrade is already waiting for the server to restart")
	}
	if err := mkdirAll(i.layout.TmpDir(), dirMode); err != nil {
		return InServiceUpgrade{}, err
	}
	archivePath, err := saveArchive(i.layout.TmpDir(), archive)
	if err != nil {
		return InServiceUpgrade{}, err
	}
	defer func() { _ = os.Remove(archivePath) }()
	staged := i.stagedBinary()
	defer func() { _ = os.Remove(staged) }()
	build, err := i.checkArchive(ctx, archivePath, staged)
	if err != nil {
		return InServiceUpgrade{}, err
	}
	if expected != "" && build.ReleaseID != expected {
		return InServiceUpgrade{}, &ArchiveError{Err: fmt.Errorf("selected %s but the archive contains %s", expected, build.ReleaseID)}
	}
	if build.ReleaseID == from {
		return InServiceUpgrade{}, ErrAlreadyAtRelease
	}
	if db.ReleaseGuard != nil {
		if err := db.ReleaseGuard(build.ReleaseID, build.BuiltAt); err != nil {
			return InServiceUpgrade{}, err
		}
	}
	required := consoleProtocolSQLite
	if db.Replicated {
		required = ConsoleProtocolReplica
	}
	protocol, err := i.checkConsoleProtocol(ctx, staged, build.ReleaseID, required)
	if err != nil {
		return InServiceUpgrade{}, err
	}
	if err := i.checkEdition(ctx, staged, build.ReleaseID, false, true, false); err != nil {
		return InServiceUpgrade{}, err
	}
	// A release from before the preflight does not know it, and its start
	// is guarded as before (only from its guard on).
	if protocol >= consoleProtocolPreflight {
		if err := i.preflightStart(ctx, staged, build.ReleaseID); err != nil {
			return InServiceUpgrade{}, err
		}
	}

	at := i.deps.now()
	entries := []backupEntry{
		{path: filepath.Join(i.layout.DataDir, "master.key"), name: backupDataPrefix + "master.key"},
		{path: i.layout.ConfigPath(), name: archiveName(i.layout, i.layout.ConfigPath())},
		{path: i.layout.helperPath(), name: helperArchivePath()},
		{path: i.layout.Binary(), name: binaryPath()},
	}
	if !db.Replicated {
		if db.Snapshot == nil {
			return InServiceUpgrade{}, errors.New("no database to snapshot")
		}
		snapshot := filepath.Join(i.layout.TmpDir(), "gpuworks.db.snapshot")
		_ = os.Remove(snapshot)
		defer func() { _ = os.Remove(snapshot) }()
		if err := db.Snapshot(snapshot); err != nil {
			return InServiceUpgrade{}, fmt.Errorf("snapshot the database: %w", err)
		}
		entries = append([]backupEntry{{path: snapshot, name: backupDataPrefix + "gpuworks.db"}}, entries...)
	}
	if err := mkdirAll(i.layout.BackupsDir, dirMode); err != nil {
		return InServiceUpgrade{}, err
	}
	backup := i.layout.BackupPath(from, at)
	if err := i.writeBackupEntries(backup, at, entries); err != nil {
		return InServiceUpgrade{}, fmt.Errorf("create the pre-upgrade backup: %w", err)
	}

	pending := PendingUpgrade{Attempt: attempt, From: from, To: build.ReleaseID, Backup: backup, By: by, StartedAt: stampNow(at), ReplicaPending: db.Replicated,
		DataDir: i.layout.DataDir}
	if err := writePending(i.layout, pending); err != nil {
		return InServiceUpgrade{}, err
	}
	if err := replaceBinary(staged, i.layout.Binary()); err != nil {
		_ = os.Remove(i.layout.PendingUpgradePath())
		return InServiceUpgrade{}, fmt.Errorf("replace the binary: %w", err)
	}
	return InServiceUpgrade{From: from, To: build.ReleaseID, Commit: build.Commit, BuiltAt: build.BuiltAt, Backup: backup}, nil
}

// checkArchive unpacks the binary to staged and asks it what it is, refusing
// what --archive refuses.
func (i *Installer) checkArchive(ctx context.Context, archivePath, staged string) (binaryBuild, error) {
	if err := extractBinary(archivePath, staged); err != nil {
		return binaryBuild{}, &ArchiveError{Err: err}
	}
	goos, goarch := currentPlatform()
	if err := checkBinaryMachine(staged, goarch); err != nil {
		return binaryBuild{}, &ArchiveError{Err: fmt.Errorf("the gpuworks binary is not for this %s/%s host: %w", goos, goarch, err)}
	}
	build, err := i.binaryBuild(ctx, staged)
	if err != nil {
		return binaryBuild{}, &ArchiveError{Err: fmt.Errorf("the gpuworks binary does not run on this %s/%s host: %w", goos, goarch, err)}
	}
	if err := checkArchiveVersion(build.ReleaseID); err != nil {
		return binaryBuild{}, &ArchiveError{Err: err}
	}
	return build, nil
}

// checkConsoleProtocol refuses a release that cannot take part in an
// in-service upgrade, and answers the protocol it speaks otherwise. Nothing
// in such a release reads the marker, so it would never confirm itself or
// roll back, and the marker it leaves behind would be read by whatever
// release starts next. `gpuworks upgrade` installs it instead: the CLI
// watches the new release itself.
func (i *Installer) checkConsoleProtocol(ctx context.Context, staged, releaseID string, required int) (int, error) {
	out, err := i.deps.Run.Output(ctx, Command{Path: staged, Args: []string{ConsoleUpgradeProtocolCommand}})
	if err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil && n >= required {
			return n, nil
		}
	}
	return 0, &ConsoleProtocolError{Release: releaseID, Required: required}
}

// saveArchive writes an uploaded archive to dir, bounded in size.
func saveArchive(dir string, archive io.Reader) (string, error) {
	f, err := os.CreateTemp(dir, "upgrade-*.tar.gz")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(archive, maxUploadedArchiveBytes+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil && n > maxUploadedArchiveBytes {
		err = &ArchiveError{Err: fmt.Errorf("the archive is larger than %d MiB", maxUploadedArchiveBytes>>20)}
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// StartGuard is what GuardStart found.
type StartGuard struct {
	// Pending is the upgrade this start belongs to, nil when there is none.
	Pending *PendingUpgrade
	// RolledBack means the snapshot was restored: the caller exits so the
	// service manager starts the previous binary.
	RolledBack bool
	// Discarded is a marker left for another release, removed without
	// counting this start.
	Discarded *PendingUpgrade
	// Finished is the snapshot of an interrupted restore this start finished.
	Finished string
	// Hold means the database must not be opened after the error GuardStart
	// returned with it: the snapshot does not hold the replicated database
	// yet, or a restore of it is half done (docs/adr/0108 decision 5).
	Hold bool
}

// GuardStart runs at every start of the server, before it opens the
// database; running is the release starting and mode the service mode
// (systemd or nohup) the install history records.
//
// It first finishes a restore of the replicated database that was
// interrupted (docs/adr/0108 decision 7). Without a marker it then does
// nothing. A marker for another release is stale (the binary was replaced
// some other way, by `gpuworks upgrade` or by hand) and is removed: counting
// against it would roll back a release that never failed. Otherwise it counts
// this start before anything else; while the snapshot still lacks the
// replicated database it copies it in, and when that fails, or when the new
// binary has used up its starts, it restores the snapshot (the database when
// the snapshot holds it, the master key, server.yaml and the previous
// binary), records the failed upgrade and removes the marker.
func GuardStart(layout Layout, running, mode string, now time.Time) (StartGuard, error) {
	return GuardStartFor(layout, running, mode, now, StartPolicy{})
}

// GuardStartFor is GuardStart for a build with the policy it starts under.
// The zero policy is GuardStart's, the community build's.
func GuardStartFor(layout Layout, running, mode string, now time.Time, policy StartPolicy) (StartGuard, error) {
	return guardStartPolicy(layout, running, mode, now, Deps{LookupGroup: osuser.LookupGroup}, policy)
}

func guardStart(layout Layout, running, mode string, now time.Time, lookupGroup func(string) (*osuser.Group, error)) (StartGuard, error) {
	return guardStartWith(layout, running, mode, now, Deps{LookupGroup: lookupGroup})
}

func guardStartWith(layout Layout, running, mode string, now time.Time, deps Deps) (StartGuard, error) {
	return guardStartPolicy(layout, running, mode, now, deps, StartPolicy{})
}

func guardStartPolicy(layout Layout, running, mode string, now time.Time, deps Deps, policy StartPolicy) (StartGuard, error) {
	installer := &Installer{layout: layout, deps: deps, errorCodes: policy.ErrorCodes}
	journal, err := readRestoreJournal(layout.DataDir)
	var foreign *ForeignRestoreError
	if errors.As(err, &foreign) {
		// Another restore is half done; the store refuses to open, naming it.
		return StartGuard{}, nil
	}
	if err != nil {
		return StartGuard{Hold: true}, err
	}
	pending, err := readPending(layout)
	if journal != nil {
		return installer.finishJournaledRestore(journal.Archive, pending, mode, now)
	}
	if err != nil || pending == nil {
		return StartGuard{}, err
	}
	if pending.To != running {
		if err := os.Remove(layout.PendingUpgradePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return StartGuard{}, err
		}
		if pending.ReplicaPending {
			// It never got its database; it is not a way back.
			_ = os.Remove(pending.Backup)
		}
		return StartGuard{Discarded: pending}, nil
	}
	hold := pending.ReplicaPending
	if !policy.Counted {
		pending.Starts++
		if err := writePending(layout, *pending); err != nil {
			return StartGuard{Hold: hold}, err
		}
	}
	if refusal, err := installer.refusesDatabase(policy); err != nil || refusal != nil {
		if err != nil {
			return StartGuard{Pending: pending, Hold: true}, err
		}
		return installer.rollBackRefusedStart(pending, mode, now, refusal)
	}
	cause := ""
	switch {
	case pending.Starts > maxUpgradeStarts:
		cause = exhaustedCause(pending)
	case pending.ReplicaPending:
		if err := installer.completeReplicaSnapshot(pending.Backup); err != nil {
			cause = fmt.Sprintf("%s did not start: the snapshot of the replicated database did not complete: %v", pending.To, err)
			break
		}
		pending.ReplicaPending = false
		if err := writePending(layout, *pending); err != nil {
			return StartGuard{Pending: pending, Hold: true}, err
		}
		return StartGuard{Pending: pending}, nil
	default:
		return StartGuard{Pending: pending}, nil
	}
	return installer.rollBackStart(pending, mode, now, cause, hold)
}

// rollBackStart restores the pending upgrade's snapshot and records the
// failure. hold carries whether the database is unsafe to open should the
// restore fail.
func (i *Installer) rollBackStart(pending *PendingUpgrade, mode string, now time.Time, cause string, hold bool) (StartGuard, error) {
	restoreErr := i.restoreBackup(pending.Backup)
	if restoreErr != nil {
		cause += "; restoring " + pending.Backup + " failed: " + restoreErr.Error()
	}
	_ = AppendHistory(i.layout.HistoryPath(), HistoryEntry{
		Attempt: pending.Attempt, RolledBack: restoreErr == nil, Action: ActionUpgrade, Result: "failed", ReleaseID: pending.To, PreviousReleaseID: pending.From,
		Backup: pending.Backup, Mode: mode, By: pending.By, At: stampNow(now), Error: cause,
	}, 0o600)
	if restoreErr != nil {
		// Leave the marker counting: the operator restores by hand, and the
		// record above says from which archive. A restore journal left behind
		// means the database is mid-restore.
		if journal, _ := readRestoreJournal(i.layout.DataDir); journal != nil {
			hold = true
		}
		return StartGuard{Pending: pending, Hold: hold}, fmt.Errorf("roll back the upgrade to %s: %w", pending.To, restoreErr)
	}
	_ = os.Remove(i.layout.PendingUpgradePath())
	return StartGuard{Pending: pending, RolledBack: true}, nil
}

// finishJournaledRestore completes the restore the journal records. When it
// was a console rollback, the failed upgrade is recorded and its marker
// removed. Either way the binary on disk may not be the one running, so the
// caller exits and the service manager starts whatever is installed now.
func (i *Installer) finishJournaledRestore(archive string, pending *PendingUpgrade, mode string, now time.Time) (StartGuard, error) {
	if err := i.restoreBackup(archive); err != nil {
		return StartGuard{Hold: true}, fmt.Errorf("finish the interrupted restore of %s: %w", archive, err)
	}
	guard := StartGuard{RolledBack: true, Finished: archive}
	if pending != nil && filepath.Clean(pending.Backup) == filepath.Clean(archive) {
		guard.Pending = pending
		_ = AppendHistory(i.layout.HistoryPath(), HistoryEntry{
			Attempt: pending.Attempt, RolledBack: true, Action: ActionUpgrade, Result: "failed", ReleaseID: pending.To, PreviousReleaseID: pending.From,
			Backup: pending.Backup, Mode: mode, By: pending.By, At: stampNow(now),
			Error: fmt.Sprintf("%s did not come up after %d starts", pending.To, maxUpgradeStarts),
		}, 0o600)
		_ = os.Remove(i.layout.PendingUpgradePath())
	}
	return guard, nil
}

// ErrHistoryNotRecorded is returned, wrapped, by a confirmation that
// succeeded but could not append its audit line. The upgrade stands: like
// every other history write, a missing record must not undo working software.
var ErrHistoryNotRecorded = errors.New("upgrade confirmed, but the install history could not be appended")

// ConfirmStart records that the pending upgrade came up: the marker goes, the
// install history gains the upgrade, and old snapshots beyond keep are pruned.
// Only failing to remove the marker fails the confirmation; a history that
// cannot be written (a log an older install left to root) is reported as
// ErrHistoryNotRecorded after the upgrade is confirmed.
func ConfirmStart(layout Layout, pending PendingUpgrade, mode string, now time.Time, keep int) error {
	historyErr := AppendHistory(layout.HistoryPath(), HistoryEntry{
		Attempt: pending.Attempt, Action: ActionUpgrade, Result: "ok", ReleaseID: pending.To, PreviousReleaseID: pending.From,
		Backup: pending.Backup, Mode: mode, By: pending.By, At: stampNow(now),
	}, 0o600)
	if err := os.Remove(layout.PendingUpgradePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	installer := &Installer{layout: layout}
	installer.pruneBackups(keep, pending.Backup)
	// The new release runs: no stopped-service install is pending.
	installer.forgetSnapshot()
	if historyErr != nil {
		return fmt.Errorf("%w: %w", ErrHistoryNotRecorded, historyErr)
	}
	return nil
}

// AbandonStart uses up the pending upgrade's starts, so the next start rolls
// back. A new binary that runs but never becomes healthy calls it before it
// exits; without it nothing would ever restart it.
func AbandonStart(layout Layout) error {
	pending, err := readPending(layout)
	if err != nil || pending == nil {
		return err
	}
	pending.Starts = maxUpgradeStarts
	return writePending(layout, *pending)
}

// WaitConfirmed polls the new server until it answers as release want, then
// confirms the upgrade. If it never does within timeout, the upgrade is
// abandoned and the returned error says so; the caller exits so the next
// start restores the snapshot.
func WaitConfirmed(ctx context.Context, layout Layout, pending PendingUpgrade, mode, probeURL string, timeout time.Duration, keep int) error {
	deadline := time.Now().Add(timeout)
	for {
		got, err := probeHealth(ctx, probeURL)
		if err == nil && (got == "" || strings.TrimSpace(got) == pending.To) {
			return ConfirmStart(layout, pending, mode, time.Now(), keep)
		}
		if time.Now().After(deadline) {
			if abandonErr := AbandonStart(layout); abandonErr != nil {
				return fmt.Errorf("%s did not answer within %s, and marking the upgrade failed did not work: %w", pending.To, timeout, abandonErr)
			}
			return fmt.Errorf("%s did not answer within %s", pending.To, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func readPending(layout Layout) (*PendingUpgrade, error) {
	data, err := os.ReadFile(layout.PendingUpgradePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pending PendingUpgrade
	if err := json.Unmarshal(data, &pending); err != nil {
		return nil, fmt.Errorf("read %s: %w", layout.PendingUpgradePath(), err)
	}
	return &pending, nil
}

func writePending(layout Layout, pending PendingUpgrade) error {
	data, err := json.MarshalIndent(pending, "", "  ")
	if err != nil {
		return err
	}
	tmp := layout.PendingUpgradePath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, layout.PendingUpgradePath())
}
