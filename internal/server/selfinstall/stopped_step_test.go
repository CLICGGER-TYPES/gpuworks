package selfinstall

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeStoppedStep is a ServiceStoppedStep that records what it saw: the
// installed binary when it was checked, the commands the installer had run
// before it was applied, and the account it was handed.
type fakeStoppedStep struct {
	t       *testing.T
	h       *harness
	pending bool
	failChk error
	failApp error

	checks       int
	checkedBin   string
	applies      int
	appliedAfter []string
	account      ServiceAccount
}

func (f *fakeStoppedStep) Check(_ context.Context, _ Runner, layout Layout) (bool, error) {
	f.checks++
	f.checkedBin = readFileIfExists(layout.Binary())
	return f.pending, f.failChk
}

func (f *fakeStoppedStep) Apply(ctx context.Context, run Runner, layout Layout, account ServiceAccount) error {
	f.applies++
	f.appliedAfter = f.h.run.executed()
	f.account = account
	if f.failApp != nil {
		return f.failApp
	}
	return run.Run(ctx, Command{Path: "stopped-step", Args: []string{"apply"}, As: &account})
}

func readFileIfExists(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}

// existingWithStep is an installed v1 running under systemd as the service
// account, about to be repaired by a newer binary that carries step.
func existingWithStep(t *testing.T, step *fakeStoppedStep) (*harness, InstallRequest) {
	t.Helper()
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.users[DefaultServiceUser] = true
	h.installSelf("new binary")
	step.t, step.h = t, h
	h.installer.WithServiceStoppedSteps(step)
	req := h.quiet()
	// Keep the installed listen addresses: they are what the stop releases.
	req.Addr, req.AddrSet = "", false
	req.ServiceUser = DefaultServiceUser
	return h, req
}

func snapshotMembers(t *testing.T, path string) map[string]string {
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
	members := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return members
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		members[hdr.Name] = string(body)
	}
}

func onlyBackup(t *testing.T, dir string) string {
	t.Helper()
	entries, _ := filepath.Glob(filepath.Join(dir, "*.tar.gz"))
	if len(entries) != 1 {
		t.Fatalf("backups = %v, want exactly one snapshot", entries)
	}
	return entries[0]
}

// A step with work is checked against the old installation, then applied
// with the service stopped, after a snapshot of the old binary and database,
// as the service account, before the service starts.
func TestInstallRunsAPendingStoppedStepWithTheServiceStoppedAfterASnapshot(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)

	h.mustInstall(req)

	// Once before the stop, once after the snapshot; both before the binary
	// is replaced.
	if step.checks != 2 || step.checkedBin != "old binary" {
		t.Fatalf("checks = %d, binary at last check = %q; want two checks before the binary is replaced", step.checks, step.checkedBin)
	}
	if step.applies != 1 {
		t.Fatalf("applies = %d", step.applies)
	}
	if step.account.Name != DefaultServiceUser || step.account.UID != uint32(os.Getuid()) || step.account.GID != uint32(os.Getegid()) {
		t.Fatalf("account = %+v, want the service account with the service group", step.account)
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl daemon-reload", "sudo chown -R", "(as gpuworks) stopped-step apply", "sudo systemctl restart gpuworks") {
		t.Fatalf("order: %v", h.run.executed())
	}
	for _, cmd := range step.appliedAfter {
		if strings.HasPrefix(cmd, "sudo systemctl restart") || strings.HasPrefix(cmd, "sudo systemctl start") {
			t.Fatalf("the service was started before the step: %v", step.appliedAfter)
		}
	}
	members := snapshotMembers(t, onlyBackup(t, h.layout.BackupsDir))
	if members["bin/gpuworks"] != "old binary" || members["data/gpuworks.db"] != "old database" || members["data/master.key"] != "old key" {
		t.Fatalf("snapshot = %v, want the installation before install changed it", members)
	}
	if !strings.HasPrefix(filepath.Base(onlyBackup(t, h.layout.BackupsDir)), "v1.0.0") {
		t.Fatalf("snapshot %s is not named after the installed release", onlyBackup(t, h.layout.BackupsDir))
	}
}

// A failed step leaves the service stopped and says how to go back.
func TestInstallLeavesTheServiceStoppedWhenAStoppedStepFails(t *testing.T) {
	step := &fakeStoppedStep{pending: true, failApp: errors.New("conversion failed")}
	h, req := existingWithStep(t, step)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "conversion failed") {
		t.Fatalf("err = %v", err)
	}
	snapshot := onlyBackup(t, h.layout.BackupsDir)
	if !strings.Contains(err.Error(), snapshot) || !strings.Contains(err.Error(), "left stopped") {
		t.Fatalf("err = %v, want the snapshot path and that the service stays stopped", err)
	}
	if h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the service was started after a failed step: %v", h.run.executed())
	}
}

// A refused check changes nothing: not the binary, not the service.
func TestInstallRefusesBeforeChangingAnythingWhenAStoppedStepCheckFails(t *testing.T) {
	step := &fakeStoppedStep{failChk: errors.New("master.key is missing")}
	h, req := existingWithStep(t, step)
	before := readFile(t, h.layout.ConfigPath())

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "master.key is missing") {
		t.Fatalf("err = %v", err)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q after a refused check", got)
	}
	if got := readFile(t, h.layout.ConfigPath()); got != before {
		t.Fatal("server.yaml changed after a refused check")
	}
	if h.run.ran("sudo systemctl stop gpuworks") || h.run.ran("sudo systemctl restart gpuworks") || step.applies != 0 {
		t.Fatalf("commands = %v, applies = %d", h.run.executed(), step.applies)
	}
}

// Without work a repair install is what it always was: no stop, no
// snapshot, no apply.
func TestInstallWithoutPendingWorkDoesNotStopTheService(t *testing.T) {
	step := &fakeStoppedStep{}
	h, req := existingWithStep(t, step)

	h.mustInstall(req)

	if step.checks != 1 || step.applies != 0 {
		t.Fatalf("checks = %d, applies = %d", step.checks, step.applies)
	}
	if h.run.ran("sudo systemctl stop gpuworks") {
		t.Fatalf("a repair without work stopped the service: %v", h.run.executed())
	}
	if backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz")); len(backups) != 0 {
		t.Fatalf("snapshots = %v", backups)
	}
}

// A cluster member is installed and upgraded by the cluster commands.
func TestInstallWithStoppedStepsRefusesAClusterMember(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	writeFile(t, filepath.Join(h.layout.DataDir, "cluster-enrollment", "config.json"), "{}", 0o600)

	_, err := h.installer.Install(context.Background(), req)
	if !errors.Is(err, ErrClusterMember) {
		t.Fatalf("err = %v, want ErrClusterMember", err)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" || step.checks != 0 || h.run.ran("sudo systemctl stop gpuworks") {
		t.Fatalf("binary = %q, checks = %d, commands = %v", got, step.checks, h.run.executed())
	}
}

// Something still serving the installation's address after the stop is not
// this service: refuse, restart what was running, change nothing.
func TestInstallRefusesAStoppedStepWhileTheAddressIsStillHeld(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	req.SkipCheck = true
	addr := h.config().Listen.Console[0]
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	_, err = h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Fatalf("err = %v", err)
	}
	if step.applies != 0 || readFile(t, h.layout.Binary()) != "old binary" {
		t.Fatalf("applies = %d, binary = %q", step.applies, readFile(t, h.layout.Binary()))
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the previous service was not started again: %v", h.run.executed())
	}
}

// Upgrade never runs the steps of the binary running it, which belong to
// the old release: a staged release that does not answer the steps
// protocol has none (upgrade_steps_test.go has the ones that do).
func TestUpgradeRunsNoStoppedStep(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.offline()
	archive := h.writeArchive("v2.0.0", []byte("new binary"))
	step := &fakeStoppedStep{pending: true, t: t, h: h}
	h.installer.WithServiceStoppedSteps(step)

	if _, err := h.installer.Upgrade(context.Background(), archiveReq(archive)); err != nil {
		t.Fatalf("upgrade: %v (stderr: %s)", err, h.errOut.String())
	}
	if step.checks != 0 || step.applies != 0 {
		t.Fatalf("checks = %d, applies = %d", step.checks, step.applies)
	}
}

// A run of install that failed after it replaced the binary leaves this
// binary installed. The next run must not offer a snapshot of it as the way
// back: it names the first run's snapshot of the earlier release, and takes
// no new one.
func TestInstallRerunNamesTheFirstRunsSnapshot(t *testing.T) {
	step := &fakeStoppedStep{pending: true, failApp: errors.New("conversion failed")}
	h, req := existingWithStep(t, step)
	if _, err := h.installer.Install(context.Background(), req); err == nil {
		t.Fatal("first run succeeded")
	}
	first := onlyBackup(t, h.layout.BackupsDir)
	if got := readFile(t, h.layout.Binary()); got != "new binary" {
		t.Fatalf("installed binary after the failed run = %q", got)
	}
	// The installed binary now answers as the new release.
	h.reportsRelease("v2.0.0")

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the snapshot "+first) {
		t.Fatalf("err = %v, want the first run's snapshot %s", err, first)
	}
	if got := onlyBackup(t, h.layout.BackupsDir); got != first {
		t.Fatalf("snapshots = %s, want only the first run's", got)
	}
	if members := snapshotMembers(t, first); members["bin/gpuworks"] != "old binary" {
		t.Fatalf("the named snapshot holds %q", members["bin/gpuworks"])
	}
}

// Without a snapshot of an earlier release, the way back is the cold backup,
// and the message says so instead of naming a snapshot of this binary.
func TestInstallRerunWithoutAnEarlierSnapshotNamesTheColdBackup(t *testing.T) {
	step := &fakeStoppedStep{pending: true, failApp: errors.New("conversion failed")}
	h, req := existingWithStep(t, step)
	writeFile(t, h.layout.Binary(), "new binary", 0o755)
	h.reportsRelease("v2.0.0")

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the cold backup") || strings.Contains(err.Error(), "restore the snapshot") {
		t.Fatalf("err = %v", err)
	}
}

// Any failure after the stop, not only the step's, leaves the service
// stopped and says how to go back.
func TestInstallFailureAfterTheStopNamesTheWayBack(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	h.installer.WithHooks(&fakeHook{name: "ukey", log: &hookLog{}, failInstall: errors.New("no udev on this host")})

	_, err := h.installer.Install(context.Background(), req)
	snapshot := onlyBackup(t, h.layout.BackupsDir)
	if err == nil || !strings.Contains(err.Error(), "no udev on this host") || !strings.Contains(err.Error(), "left stopped") || !strings.Contains(err.Error(), snapshot) {
		t.Fatalf("err = %v", err)
	}
	if step.applies != 0 || h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("applies = %d, commands = %v", step.applies, h.run.executed())
	}
}

// A snapshot that would not fit is refused before the service is stopped.
func TestInstallRefusesAStoppedStepWithoutSpaceForTheSnapshot(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	h.installer.deps.FreeBytes = func(string) (uint64, error) { return 4, nil }
	req.SkipCheck = true // preflight's own 2 GiB check would refuse first

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "pre-install snapshot needs") || !strings.Contains(err.Error(), "this run changed nothing") {
		t.Fatalf("err = %v", err)
	}
	if h.run.ran("sudo systemctl stop gpuworks") || readFile(t, h.layout.Binary()) != "old binary" {
		t.Fatalf("commands = %v", h.run.executed())
	}
}

// With no installation on record, preflight's address check is the only
// thing standing in for the stop; --skip-check skips it, so install refuses.
func TestInstallRefusesAStoppedStepWithoutAnInstallationUnderSkipCheck(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.installSelf("new binary")
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "hand-made database", 0o600)
	step := &fakeStoppedStep{pending: true, t: t, h: h}
	h.installer.WithServiceStoppedSteps(step)
	req := h.quiet()
	req.SkipCheck = true

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "--skip-check") || step.applies != 0 {
		t.Fatalf("err = %v, applies = %d", err, step.applies)
	}
	if fileExists(h.layout.Binary()) {
		t.Fatal("the binary was installed")
	}
}

// A snapshot that fails to write starts the previous service again and
// changes nothing.
func TestInstallRestartsTheServiceWhenTheSnapshotFails(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	// backups/ that cannot be written to: the snapshot fails after the stop.
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	if err := os.MkdirAll(h.layout.BackupsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.layout.BackupsDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.layout.BackupsDir, 0o700) })

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "create the pre-install snapshot") || !strings.Contains(err.Error(), "this run changed nothing") {
		t.Fatalf("err = %v", err)
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the previous service was not started again: %v", h.run.executed())
	}
	if readFile(t, h.layout.Binary()) != "old binary" || step.applies != 0 {
		t.Fatalf("binary = %q, applies = %d", readFile(t, h.layout.Binary()), step.applies)
	}
}

// The way back named on a rerun is the snapshot the first run recorded, not
// whichever snapshot of another release is newest in backups/.
func TestInstallRerunNamesTheRecordedSnapshotNotTheNewest(t *testing.T) {
	step := &fakeStoppedStep{pending: true, failApp: errors.New("conversion failed")}
	h, req := existingWithStep(t, step)
	if _, err := h.installer.Install(context.Background(), req); err == nil {
		t.Fatal("first run succeeded")
	}
	first := onlyBackup(t, h.layout.BackupsDir)
	// A snapshot of yet another release, newer on disk.
	other := filepath.Join(h.layout.BackupsDir, "v0.9.0-20991231T000000Z.tar.gz")
	writeFile(t, other, "an unrelated snapshot", 0o600)
	h.reportsRelease("v2.0.0")

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the snapshot "+first) || strings.Contains(err.Error(), other) {
		t.Fatalf("err = %v, want the recorded snapshot %s", err, first)
	}
}

// A successful install forgets the recorded snapshot: a later failed run
// takes its own.
func TestInstallForgetsTheRecordedSnapshotOnSuccess(t *testing.T) {
	h, req, step, _ := failedFirstRun(t, true)
	if _, err := os.Stat(filepath.Join(h.layout.DataDir, pendingInstallName)); err != nil {
		t.Fatalf("the failed run left no record: %v", err)
	}
	step.failApp = nil
	h.mustInstall(req)
	if _, err := os.Stat(filepath.Join(h.layout.DataDir, pendingInstallName)); !os.IsNotExist(err) {
		t.Fatalf("the record outlived a successful install: %v", err)
	}
}

// Every failure point between the stop and the start leaves the service
// stopped and names the way back.
func TestInstallEveryFailureAfterTheStopNamesTheWayBack(t *testing.T) {
	for _, fail := range []string{"sudo useradd", "sudo systemctl daemon-reload", "sudo chown", "sudo hook-ukey"} {
		t.Run(fail, func(t *testing.T) {
			step := &fakeStoppedStep{pending: true}
			h, req := existingWithStep(t, step)
			if fail == "sudo useradd" {
				// The account is missing; useradd and its busybox fallback fail.
				h.users[DefaultServiceUser] = false
				h.run.fail["sudo adduser"] = errors.New("injected sudo useradd")
			}
			h.installer.WithHooks(&fakeHook{name: "ukey", log: &hookLog{}})
			h.run.fail[fail] = errors.New("injected " + fail)

			_, err := h.installer.Install(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), "injected "+fail) || !strings.Contains(err.Error(), "left stopped") ||
				!strings.Contains(err.Error(), onlyBackup(t, h.layout.BackupsDir)) {
				t.Fatalf("err = %v", err)
			}
			if step.applies != 0 || h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
				t.Fatalf("applies = %d, commands = %v", step.applies, h.run.executed())
			}
		})
	}
}

// The checks run again once the snapshot is written, so a step whose
// precondition the snapshot used up (free space) refuses before anything
// is replaced: the service is started again and the new snapshot removed.
func TestInstallChecksAgainAfterTheSnapshot(t *testing.T) {
	step := &recheckStep{fakeStoppedStep: fakeStoppedStep{pending: true}}
	h, req := existingWithStep(t, &step.fakeStoppedStep)
	h.installer.WithServiceStoppedSteps(step)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "no space left after the snapshot") || !strings.Contains(err.Error(), "this run changed nothing") {
		t.Fatalf("err = %v", err)
	}
	if step.checks != 2 || step.applies != 0 || readFile(t, h.layout.Binary()) != "old binary" {
		t.Fatalf("checks = %d, applies = %d, binary = %q", step.checks, step.applies, readFile(t, h.layout.Binary()))
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the service was not started again: %v", h.run.executed())
	}
	if backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz")); len(backups) != 0 {
		t.Fatalf("snapshots left: %v", backups)
	}
}

// recheckStep passes its first check and refuses the second.
type recheckStep struct{ fakeStoppedStep }

func (r *recheckStep) Check(ctx context.Context, run Runner, layout Layout) (bool, error) {
	pending, _ := r.fakeStoppedStep.Check(ctx, run, layout)
	if r.checks == 2 {
		return false, errors.New("no space left after the snapshot")
	}
	return pending, nil
}

// failedFirstRun runs install once with a step whose Apply fails, and
// returns the snapshot it took; the installed binary is then this one.
// sameRelease makes the new binary report the old release id, as an
// open-source build and a separately built server of one tag do.
func failedFirstRun(t *testing.T, sameRelease bool) (*harness, InstallRequest, *fakeStoppedStep, string) {
	t.Helper()
	step := &fakeStoppedStep{pending: true, failApp: errors.New("conversion failed")}
	h, req := existingWithStep(t, step)
	if _, err := h.installer.Install(context.Background(), req); err == nil {
		t.Fatal("first run succeeded")
	}
	first := onlyBackup(t, h.layout.BackupsDir)
	if got := snapshotMembers(t, first)["bin/gpuworks"]; got != "old binary" {
		t.Fatalf("first snapshot holds %q", got)
	}
	if !sameRelease {
		h.reportsRelease("v2.0.0")
	}
	return h, req, step, first
}

// Old and new binaries of one release id: the rerun still names the first
// run's snapshot and takes no other.
func TestInstallRerunOfTheSameReleaseNamesTheFirstSnapshot(t *testing.T) {
	h, req, _, first := failedFirstRun(t, true)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the snapshot "+first) || strings.Contains(err.Error(), "cold backup") {
		t.Fatalf("err = %v, want %s", err, first)
	}
	if got := onlyBackup(t, h.layout.BackupsDir); got != first {
		t.Fatalf("snapshots = %s", got)
	}
}

// One release id and an older upgrade snapshot in backups/: the rerun names
// the first run's snapshot, never the older one, which would lose data.
func TestInstallRerunOfTheSameReleaseIgnoresAnOlderUpgradeSnapshot(t *testing.T) {
	h, req, _, first := failedFirstRun(t, true)
	older := filepath.Join(h.layout.BackupsDir, "v0.9.0-20250101T000000Z.tar.gz")
	writeFile(t, older, "an older upgrade's snapshot", 0o600)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the snapshot "+first) || strings.Contains(err.Error(), older) {
		t.Fatalf("err = %v, want %s", err, first)
	}
}

// The recorded snapshot was removed: the rerun does not guess another one;
// it names the cold backup.
func TestInstallRerunWhoseRecordedSnapshotIsGoneNamesTheColdBackup(t *testing.T) {
	h, req, _, first := failedFirstRun(t, false)
	older := filepath.Join(h.layout.BackupsDir, "v0.9.0-20250101T000000Z.tar.gz")
	writeFile(t, older, "an older upgrade's snapshot", 0o600)
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the cold backup") || strings.Contains(err.Error(), older) {
		t.Fatalf("err = %v", err)
	}
}

// The record names the binary its snapshot holds; a record whose snapshot
// holds this very binary is no way back.
func TestInstallRerunIgnoresARecordOfThisBinary(t *testing.T) {
	h, req, _, first := failedFirstRun(t, true)
	self, err := fileSum(h.installer.self)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(h.layout.DataDir, pendingInstallName),
		`{"snapshot":"`+first+`","replaced_sha256":"`+self+`"}`, 0o600)

	_, err = h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the cold backup") {
		t.Fatalf("err = %v", err)
	}
}

// A service that starts but never becomes healthy keeps the record, so the
// next run still names the first snapshot.
func TestInstallKeepsTheRecordWhenTheServiceNeverBecomesHealthy(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	h.healthErr = errors.New("connection refused")

	if _, err := h.installer.Install(context.Background(), req); err == nil {
		t.Fatal("install succeeded with an unhealthy service")
	}
	if _, err := os.Stat(filepath.Join(h.layout.DataDir, pendingInstallName)); err != nil {
		t.Fatalf("the record was removed: %v", err)
	}
}

// A different build installed over a pending install (B failed, then B.1):
// the record still names the snapshot of the binary B replaced, and B.1's
// failure names it, not a snapshot of B.
func TestInstallOfAnotherBuildOverAPendingInstallKeepsTheRecord(t *testing.T) {
	h, req, step, first := failedFirstRun(t, false)
	h.installSelf("newer binary")
	h.installer.WithServiceStoppedSteps(step)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the snapshot "+first) {
		t.Fatalf("err = %v, want %s", err, first)
	}
	if got := onlyBackup(t, h.layout.BackupsDir); got != first {
		t.Fatalf("snapshots = %s, want only %s", got, first)
	}
}

// The operator restored the recorded snapshot by hand: the installed binary
// is the one it holds again, so the rerun takes a fresh snapshot (it has
// the newest data) and records that one.
func TestInstallRerunAfterAManualRestoreTakesAFreshSnapshot(t *testing.T) {
	h, req, _, first := failedFirstRun(t, false)
	writeFile(t, h.layout.Binary(), "old binary", 0o755)
	h.reportsRelease("v1.0.0")
	h.now = h.now.Add(time.Hour)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || strings.Contains(err.Error(), "restore the snapshot "+first) || strings.Contains(err.Error(), "cold backup") {
		t.Fatalf("err = %v, want a fresh snapshot", err)
	}
	backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz"))
	var fresh string
	for _, b := range backups {
		if b != first {
			fresh = b
		}
	}
	if len(backups) != 2 || fresh == "" || !strings.Contains(err.Error(), "restore the snapshot "+fresh) {
		t.Fatalf("snapshots = %v, err = %v", backups, err)
	}
	if got := snapshotMembers(t, fresh)["bin/gpuworks"]; got != "old binary" {
		t.Fatalf("the fresh snapshot holds %q", got)
	}
	raw := readFile(t, filepath.Join(h.layout.DataDir, pendingInstallName))
	if !strings.Contains(raw, fresh) {
		t.Fatalf("record = %s, want it to name %s", raw, fresh)
	}
}

// A refusal claims only what is true: this run changed nothing, and when a
// pending install is on record, an earlier run already replaced the binary
// and the way back is that run's snapshot.
func TestInstallRefusalOnARerunSaysAnEarlierRunReplacedTheBinary(t *testing.T) {
	h, req, step, first := failedFirstRun(t, false)
	step.failApp = nil
	step.failChk = errors.New("master.key is missing")

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), "this run changed nothing") ||
		!strings.Contains(err.Error(), "already replaced") || !strings.Contains(err.Error(), first) {
		t.Fatalf("err = %v", err)
	}
}

// Without a record a refusal still says only what this run did.
func TestInstallRefusalWithoutARecordClaimsOnlyThisRun(t *testing.T) {
	step := &fakeStoppedStep{pending: true, failChk: errors.New("master.key is missing")}
	h, req := existingWithStep(t, step)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), "this run changed nothing") ||
		strings.Contains(err.Error(), "already replaced") {
		t.Fatalf("err = %v", err)
	}
}

// A record outlives a run whose service started but never became healthy;
// once no step reports work any more, the next install drops it.
func TestInstallDropsTheRecordWhenNoStepHasWork(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	h.healthErr = errors.New("connection refused")
	if _, err := h.installer.Install(context.Background(), req); err == nil {
		t.Fatal("install succeeded with an unhealthy service")
	}
	record := filepath.Join(h.layout.DataDir, pendingInstallName)
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("no record after the unhealthy run: %v", err)
	}
	h.healthErr = nil
	step.pending = false

	h.mustInstall(req)
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("the record outlived a run with no work: %v", err)
	}
}

// readRecord is the pending-install record, or the zero record.
func readRecord(t *testing.T, h *harness) pendingInstall {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.layout.DataDir, pendingInstallName))
	if err != nil {
		return pendingInstall{}
	}
	var record pendingInstall
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func sumOf(t *testing.T, content string) string {
	t.Helper()
	return sha256Hex([]byte(content))
}

// Row: no record, the installed binary is not this one. A fresh snapshot,
// recorded with the binary it holds, the one this run installs, and the
// database as it is.
func TestRecordRowNoRecordFreshSnapshotIsRecorded(t *testing.T) {
	step := &fakeStoppedStep{pending: true, failApp: errors.New("conversion failed")}
	h, req := existingWithStep(t, step)
	if _, err := h.installer.Install(context.Background(), req); err == nil {
		t.Fatal("install succeeded")
	}
	record := readRecord(t, h)
	if record.Snapshot != onlyBackup(t, h.layout.BackupsDir) || record.ReplacedSHA256 != sumOf(t, "old binary") ||
		record.InstalledSHA256 != sumOf(t, "new binary") || record.Data == "" {
		t.Fatalf("record = %+v", record)
	}
}

// Row: a record, its snapshot present, the installed binary is the one the
// failing run put in place, the data unchanged: reuse, and record this
// run's binary as the installed one before replacing it.
func TestRecordRowReuseRewritesTheInstalledBinary(t *testing.T) {
	h, req, step, first := failedFirstRun(t, false)
	h.installSelf("newer binary")
	h.installer.WithServiceStoppedSteps(step)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the snapshot "+first) {
		t.Fatalf("err = %v", err)
	}
	record := readRecord(t, h)
	if record.Snapshot != first || record.ReplacedSHA256 != sumOf(t, "old binary") || record.InstalledSHA256 != sumOf(t, "newer binary") {
		t.Fatalf("record = %+v", record)
	}
	// And the rerun of that build reuses it again.
	if _, err := h.installer.Install(context.Background(), req); err == nil || !strings.Contains(err.Error(), "restore the snapshot "+first) {
		t.Fatalf("rerun of the newer build: %v", err)
	}
}

// Row: a record whose snapshot is gone, the installed binary the one the
// failing run put in place: the cold backup, no snapshot of that binary.
func TestRecordRowSnapshotGoneNamesTheColdBackupWithoutASnapshot(t *testing.T) {
	h, req, _, first := failedFirstRun(t, false)
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "restore the cold backup") {
		t.Fatalf("err = %v", err)
	}
	if backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz")); len(backups) != 0 {
		t.Fatalf("a snapshot of the failed build was taken: %v", backups)
	}
}

// Row: a record, but the database changed since (something served on it):
// the recorded snapshot is out of date; take a fresh one.
func TestRecordRowChangedDataTakesAFreshSnapshot(t *testing.T) {
	h, req, _, first := failedFirstRun(t, true)
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "newer database", 0o600)
	h.now = h.now.Add(time.Hour)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || strings.Contains(err.Error(), first) {
		t.Fatalf("err = %v, want a fresh snapshot, not %s", err, first)
	}
	// The fresh snapshot holds this (failed) build with the newest data: it
	// keeps the data, and the way back to the earlier release is the cold
	// backup.
	backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz"))
	var fresh string
	for _, b := range backups {
		if b != first {
			fresh = b
		}
	}
	if fresh == "" || snapshotMembers(t, fresh)["data/gpuworks.db"] != "newer database" || !strings.Contains(err.Error(), "restore the cold backup") {
		t.Fatalf("snapshots = %v, err = %v", backups, err)
	}
}

// The reviewer's first scenario: B fails, the operator restores A by hand,
// upgrades to another release D that runs for months, then installs E. E
// takes a fresh snapshot of D's data and records it; snap1 is never named.
func TestRecordRestoreThenUpgradeThenInstallTakesAFreshSnapshot(t *testing.T) {
	h, req, step, first := failedFirstRun(t, false)
	writeFile(t, h.layout.Binary(), "release D", 0o755)
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "months of newer data", 0o600)
	h.reportsRelease("v1.5.0")
	h.now = h.now.Add(90 * 24 * time.Hour)
	h.installSelf("release E")
	h.installer.WithServiceStoppedSteps(step)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || strings.Contains(err.Error(), first) {
		t.Fatalf("err = %v names the stale %s", err, first)
	}
	record := readRecord(t, h)
	if record.Snapshot == first || record.ReplacedSHA256 != sumOf(t, "release D") || record.InstalledSHA256 != sumOf(t, "release E") {
		t.Fatalf("record = %+v", record)
	}
	members := snapshotMembers(t, record.Snapshot)
	if members["data/gpuworks.db"] != "months of newer data" || members["bin/gpuworks"] != "release D" {
		t.Fatalf("the fresh snapshot holds %v", members)
	}
}

// A successful upgrade leaves no install pending: it clears the record.
func TestRecordIsClearedByASuccessfulUpgrade(t *testing.T) {
	h, _, step, _ := failedFirstRun(t, false)
	step.pending = false
	h.offline()
	archive := h.writeArchive("v3.0.0", []byte("release F"))
	if _, err := h.installer.Upgrade(context.Background(), archiveReq(archive)); err != nil {
		t.Fatalf("upgrade: %v (stderr: %s)", err, h.errOut.String())
	}
	if _, err := os.Stat(filepath.Join(h.layout.DataDir, pendingInstallName)); !os.IsNotExist(err) {
		t.Fatalf("the record outlived a successful upgrade: %v", err)
	}
}

// A confirmed console upgrade clears the record too.
func TestRecordIsClearedByAConfirmedConsoleUpgrade(t *testing.T) {
	h, _ := stageForGuard(t)
	record := filepath.Join(h.layout.DataDir, pendingInstallName)
	writeFile(t, record, `{"snapshot":"x","replaced_sha256":"a","installed_sha256":"b","data":"c"}`, 0o600)
	guard, err := GuardStart(h.layout, "v2.0.0", ModeSystemd, time.Now())
	if err != nil || guard.Pending == nil {
		t.Fatal(guard, err)
	}
	if err := ConfirmStart(h.layout, *guard.Pending, ModeSystemd, time.Now(), DefaultBackupKeep); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("the record outlived a confirmed console upgrade: %v", err)
	}
}
