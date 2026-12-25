package selfinstall

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// An upgrade by a build that registers stopped-service steps runs the steps
// of the release it stages (docs/adr/0093 amendment R2). A build without
// steps never reaches anything in this file: it upgrades as it always did.

// stagedStepsPlan asks the staged release, before anything is changed,
// whether this upgrade runs its steps: over the replicated database the
// staged release must keep it in its upgrade snapshot (R6), and a release
// that answers the steps protocol must answer its check. pending reports
// that its steps have work; a refusal is the step's code.
func (i *Installer) stagedStepsPlan(ctx context.Context, staged, release string, account ServiceAccount) (pending bool, err error) {
	if len(i.stoppedSteps) == 0 {
		return false, nil
	}
	if err := i.checkReplicaTarget(ctx, staged, release); err != nil {
		return false, err
	}
	answered, err := i.probeStagedSteps(ctx, staged, release)
	if err != nil || !answered {
		return false, err
	}
	pending, err = i.checkStagedSteps(ctx, staged, release, account)
	if err != nil || !pending {
		return false, err
	}
	return true, i.refuseSudoPrompt(ctx, account, "upgrade")
}

// refuseSudoPrompt refuses, before the service is stopped, a run whose steps
// would reach the service account through a sudo that asks for a password:
// they run outside the terminal's foreground process group, where sudo
// cannot ask, and `sudo -n` would fail them half way with the service
// stopped. Root, and the service account itself, need no sudo.
func (i *Installer) refuseSudoPrompt(ctx context.Context, account ServiceAccount, command string) error {
	euid := i.deps.Euid()
	if euid == 0 || euid == int(account.UID) {
		return nil
	}
	if err := i.deps.Run.Run(ctx, Command{Path: SudoProgram, Args: []string{"-n", "true"}, Stderr: io.Discard}); err != nil {
		return fmt.Errorf("the steps of this %s run as %s through sudo, which would ask for a password once the service is stopped and out of reach of this terminal (%v); run `sudo -v` first, or run %s as root", command, account.Name, err, command)
	}
	return nil
}

// verifySnapshot reads the snapshot just written back before the steps may
// change the data it holds: it must open and decompress to its end, hold the
// binary and the master key, and hold the SQLite database (when there is
// one) at its size on disk.
func (i *Installer) verifySnapshot(path string) error {
	members, err := snapshotSizes(path)
	if err != nil {
		return fmt.Errorf("read the snapshot %s back: %w", path, err)
	}
	for _, name := range []string{binaryPath(), backupDataPrefix + "master.key"} {
		if _, ok := members[name]; !ok {
			return fmt.Errorf("the snapshot %s holds no %s", path, name)
		}
	}
	if info, err := os.Stat(filepath.Join(i.layout.DataDir, "gpuworks.db")); err == nil {
		if size, ok := members[backupDataPrefix+"gpuworks.db"]; !ok || size != info.Size() {
			return fmt.Errorf("the snapshot %s does not hold gpuworks.db as it is on disk (%d bytes in the snapshot, %d on disk)", path, size, info.Size())
		}
	}
	return nil
}

// snapshotSizes reads a snapshot to its end and returns its regular members'
// sizes by name.
func snapshotSizes(path string) (map[string]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	members := map[string]int64{}
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return members, nil
		}
		if err != nil {
			return nil, err
		}
		n, err := io.Copy(io.Discard, reader)
		if err != nil {
			return nil, err
		}
		if header.Typeflag == tar.TypeReg {
			members[filepath.Clean(header.Name)] = n
		}
	}
}

// checkReplicaTarget refuses to replace a server on the replicated database
// with a release whose upgrade snapshot does not hold it: one that speaks
// console upgrade protocol below 2, or does not know the question.
func (i *Installer) checkReplicaTarget(ctx context.Context, staged, release string) error {
	replica, err := i.layout.hasReplica()
	if err != nil || !replica {
		return err
	}
	if err := i.verifyStagedBeforeExec(staged); err != nil {
		return fmt.Errorf("refusing to inspect staged binary protocol: %w", err)
	}
	out, err := i.deps.Run.Output(ctx, Command{Path: staged, Args: []string{ConsoleUpgradeProtocolCommand}})
	protocol := 0
	if err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil {
			protocol = n
		}
	}
	if protocol >= ConsoleProtocolReplica {
		return nil
	}
	return &ReplicaTargetError{Release: release, Protocol: protocol, Required: ConsoleProtocolReplica}
}

// upgradeWithSteps finishes an upgrade whose staged release has steps with
// work, once the snapshot is checked (checkBeforeSteps) and the install
// hooks have run: it records the snapshot as the way back of a pending
// install, puts the binary and its helper in place, runs the installed
// release's steps and starts it. A failure to write the record rolls back
// from the snapshot (the hooks may have replaced files). Once the record is
// written nothing is rolled back: a failure leaves the service stopped (or,
// when it was started, to its service manager) and is an UpgradeHeldError
// naming the snapshot.
func (i *Installer) upgradeWithSteps(ctx context.Context, req UpgradeRequest, inst installation, svc Service, staged string, account ServiceAccount, report *UpgradeReport) error {
	replaced, err := fileSum(i.layout.Binary())
	if err == nil {
		var installed string
		if installed, err = fileSum(staged); err == nil {
			err = i.writeRecord(ctx, pendingInstall{Snapshot: report.Backup, ReplacedSHA256: replaced, InstalledSHA256: installed})
		}
	}
	if err != nil {
		// The hooks have run and may have replaced installed files: the
		// snapshot puts them back, with the previous version.
		cause := fmt.Errorf("record the pre-upgrade snapshot: %w", err)
		i.rollback(ctx, svc, inst, report.Backup, req.Addr, report, cause)
		return fmt.Errorf("upgrade to %s failed before its steps ran and was rolled back to %s (backup: %s): %w",
			report.To, report.From, report.Backup, cause)
	}
	// From the record on, the upgrade goes to its end and reports, whatever
	// signal the command gets: the steps change the data, and only a report
	// and a refreshed record keep the snapshot the way back.
	ctx = context.WithoutCancel(ctx)
	i.supersedeConsoleUpgrade(ctx, report.From, ActionUpgrade)
	if cause := i.applyStepsAndStart(ctx, svc, inst.ServiceUser, staged, req.Addr, account, report.To); cause != nil {
		return i.holdUpgrade(ctx, report, cause)
	}
	i.finishUpgrade(ctx, req, report)
	return nil
}

// checkBeforeSteps reads the snapshot back and checks the staged steps again
// (the snapshot may have used the space they need). Both are read-only and
// run before the install hooks: a refusal removes the snapshot and starts
// the previous version again, and nothing was changed.
func (i *Installer) checkBeforeSteps(ctx context.Context, svc Service, staged string, wasActive bool, account ServiceAccount, report *UpgradeReport) error {
	refuse := func(err error) error {
		_ = os.Remove(report.Backup)
		report.Backup = ""
		if wasActive {
			if startErr := svc.Start(ctx); startErr != nil {
				i.io.Warn("warning: could not restart the service: %v", startErr)
			}
		}
		return fmt.Errorf("%w; %s", err, i.changedSoFar())
	}
	if err := i.verifySnapshot(report.Backup); err != nil {
		return refuse(err)
	}
	if _, err := i.checkStagedSteps(ctx, staged, report.To, account); err != nil {
		return refuse(fmt.Errorf("%w (checked again after the snapshot)", err))
	}
	return nil
}

// applyStepsAndStart puts the staged binary and helper in place, hands the
// tree back, runs the installed release's steps and starts the service.
func (i *Installer) applyStepsAndStart(ctx context.Context, svc Service, serviceUser, staged, addr string, account ServiceAccount, want string) error {
	if err := i.installStagedHelper(ctx); err != nil {
		return fmt.Errorf("replace the database helper: %w", err)
	}
	if err := i.installStagedBinary(ctx, staged); err != nil {
		return fmt.Errorf("replace the binary: %w", err)
	}
	if err := i.chownTree(ctx, serviceUser); err != nil {
		return err
	}
	i.io.Say("running the steps of %s with the service stopped", want)
	if err := i.applyStagedSteps(ctx, want, account); err != nil {
		return err
	}
	if err := svc.Start(ctx); err != nil {
		return err
	}
	probe, err := healthURL(addr)
	if err != nil {
		return err
	}
	if err := i.waitHealthy(ctx, svc, probe, want); err != nil {
		i.io.Warn("the new version did not become healthy; check %s", i.layout.LogFile())
		return err
	}
	return nil
}

// holdUpgrade records an upgrade that failed after its record was written.
// The record's database fingerprint is refreshed, so the install that
// follows keeps this snapshot as its way back.
func (i *Installer) holdUpgrade(ctx context.Context, report *UpgradeReport, cause error) error {
	i.refreshRecordData(ctx)
	held := &UpgradeHeldError{Release: report.To, Backup: report.Backup, Err: cause}
	_ = i.appendInstalled(ctx, i.layout.HistoryPath(), HistoryEntry{
		Action: ActionUpgrade, Result: "failed", ReleaseID: report.To,
		PreviousReleaseID: report.From, Backup: report.Backup, Mode: report.Mode,
		By: currentUserName(), At: stampNow(i.deps.now()), Error: i.historyError(held),
	}, 0o600)
	return held
}

// supersedeConsoleUpgrade removes this installation's console upgrade marker
// when a stopped-service install or upgrade records its own snapshot: the
// marker's snapshot is no longer the way back, and after the steps convert
// the database a start that counted against it would restore a SQLite
// snapshot beside the result. A marker for the installed release is an
// unconfirmed console upgrade, whose snapshot is the last release that ran:
// the history gains a failed upgrade superseded by command, naming it.
func (i *Installer) supersedeConsoleUpgrade(ctx context.Context, installed, command string) {
	pending, err := readPending(i.layout)
	if err != nil || pending == nil {
		if err != nil {
			i.io.Warn("warning: could not read the console upgrade marker: %v", err)
		}
		return
	}
	if pending.To == installed {
		_ = i.appendInstalled(ctx, i.layout.HistoryPath(), HistoryEntry{
			Attempt: pending.Attempt, Action: ActionUpgrade, Result: "failed", ReleaseID: pending.To,
			PreviousReleaseID: pending.From, Backup: pending.Backup, By: pending.By,
			At: stampNow(i.deps.now()), Error: fmt.Sprintf("superseded by `%s`", command),
		}, 0o600)
		i.io.Say("an earlier way back: %s", pending.Backup)
	}
	if err := os.Remove(i.layout.PendingUpgradePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		i.io.Warn("warning: could not remove the console upgrade marker %s: %v", i.layout.PendingUpgradePath(), err)
	}
}

// historyError is the text the install history records for err: with the
// build's product code in front when its mapping gives one, the error as it
// is otherwise.
func (i *Installer) historyError(err error) string {
	return historyText(i.errorCodes, err)
}
