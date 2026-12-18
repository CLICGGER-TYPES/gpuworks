package selfinstall

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The upgrade of a build with stopped-service steps runs those of the
// release it stages (docs/adr/0093 amendment R2). The staged binary is
// answered here in the exact format the core's `service-stopped-steps`
// prints (StepsAnswer, one JSON line); internal/testenv/extmodule runs the
// same orchestration against a real subprocess of the command line.

// stepsUpgrade is an installation of v1 under systemd as the service
// account, an archive of v2 holding the binary and the database helper, and
// an installer that registers a stopped-service step (its own steps never
// run: the staged release's answer decides).
func stepsUpgrade(t *testing.T) (*harness, string, *fakeStoppedStep) {
	t.Helper()
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.users[DefaultServiceUser] = true
	h.offline()
	archive := h.writeArchiveWith("v2.0.0", map[string]string{binaryName: "new binary", helperName: "new helper"})
	own := &fakeStoppedStep{t: t, h: h, pending: true}
	h.installer.WithServiceStoppedSteps(own)
	return h, archive, own
}

func answer(t *testing.T, a StepsAnswer) string {
	t.Helper()
	line, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

func pendingAnswer(t *testing.T, pending bool) string {
	return answer(t, StepsAnswer{Pending: &pending})
}

// stagedSteps makes the staged binary answer `version` with protocol and
// `check` with check ("" leaves check unanswered).
func (h *harness) stagedSteps(protocol, check string) {
	h.run.mu.Lock()
	defer h.run.mu.Unlock()
	for _, bin := range h.stagedBinaryPaths() {
		verCmd := h.asSelf() + bin + " " + ServiceStoppedStepsCommand + " version"
		chkCmd := h.asSelf() + bin + " " + ServiceStoppedStepsCommand + " check --dir " + h.layout.Dir
		if protocol != "" {
			h.run.output[verCmd] = protocol
		} else {
			h.run.fail[verCmd] = exitError(2)
		}
		if check != "" {
			h.run.output[chkCmd] = check
		}
	}
}

// installedApplies makes the installed binary (after the swap) answer
// `apply` with out.
func (h *harness) installedApplies(out string) {
	h.run.mu.Lock()
	defer h.run.mu.Unlock()
	h.run.output[h.applyCommand()] = out
}

func (h *harness) applyCommand() string {
	return h.asSelf() + h.layout.Binary() + " " + ServiceStoppedStepsCommand + " apply --dir " + h.layout.Dir +
		" --user " + DefaultServiceUser + " --uid " + strconv.Itoa(os.Getuid()) + " --gid " + strconv.Itoa(os.Getegid())
}

const protocolOne = `{"protocol":1}` + "\n"

// asSelf is how a command run as this process's own account reads: the
// step commands run so, with the fixed environment (stepsSelf).
func (h *harness) asSelf() string { return "(as " + h.installer.stepsSelf().Name + ") " }

func (h *harness) stagedVersionCommand() string {
	return h.asSelf() + filepath.Join(h.layout.upgradeStagingDir(), binaryName+".new") + " " + ServiceStoppedStepsCommand + " version"
}

func (h *harness) stagedCheckCommand() string {
	return h.asSelf() + filepath.Join(h.layout.upgradeStagingDir(), binaryName+".new") + " " + ServiceStoppedStepsCommand + " check --dir " + h.layout.Dir
}

func recordOf(t *testing.T, h *harness) (pendingInstall, bool) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.layout.DataDir, pendingInstallName))
	if errors.Is(err, os.ErrNotExist) {
		return pendingInstall{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var record pendingInstall
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	return record, true
}

func historyOf(t *testing.T, h *harness) []HistoryEntry {
	t.Helper()
	entries, err := ReadHistory(h.layout.HistoryPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return entries
}

// assertUntouched checks that a refused upgrade changed nothing: the
// binary, the database, the service, the snapshots, the record.
func assertUpgradeChangedNothing(t *testing.T, h *harness) {
	t.Helper()
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q", got)
	}
	if got := readFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db")); got != "old database" {
		t.Fatalf("database = %q", got)
	}
	if h.run.ran("sudo systemctl stop gpuworks") {
		t.Fatalf("a refused upgrade stopped the service: %v", h.run.executed())
	}
	if backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz")); len(backups) != 0 {
		t.Fatalf("a refused upgrade left snapshots: %v", backups)
	}
	if _, ok := recordOf(t, h); ok {
		t.Fatal("a refused upgrade wrote the pending-install record")
	}
	if _, err := os.Stat(filepath.Join(h.layout.Dir, helperName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused upgrade installed the helper: %v", err)
	}
	assertNotStaged(t, h)
	if _, err := os.Stat(filepath.Join(h.layout.TmpDir(), helperName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the staged helper was left behind: %v", err)
	}
}

// A staged release that pends: checked before anything changes and again
// after the snapshot, the record written, the binary and helper put in
// place, the installed release's apply run with the service stopped and
// then the service started. The upgrade's own steps never run.
func TestUpgradeRunsTheStagedReleasesStepsWithTheServiceStopped(t *testing.T) {
	h, archive, own := stepsUpgrade(t)
	h.stagedSteps(protocolOne, pendingAnswer(t, true))
	h.installedApplies(answer(t, StepsAnswer{Done: true}))
	var replacedAtApply, helperAtApply, recordAtApply string
	h.run.on = func(cmd Command) {
		if cmd.String() == h.applyCommand() {
			replacedAtApply = readFileIfExists(h.layout.Binary())
			helperAtApply = readFileIfExists(filepath.Join(h.layout.Dir, helperName))
			recordAtApply = readFileIfExists(filepath.Join(h.layout.DataDir, pendingInstallName))
		}
	}

	report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	if err != nil {
		t.Fatalf("upgrade: %v (stderr: %s)", err, h.errOut.String())
	}
	check := h.stagedCheckCommand()
	if !h.run.ranInOrder(h.stagedVersionCommand(), check, "sudo systemctl stop gpuworks", check, h.applyCommand(), "sudo systemctl restart gpuworks") {
		t.Fatalf("order: %v", h.run.executed())
	}
	if own.checks != 0 || own.applies != 0 {
		t.Fatalf("the upgrading binary's own steps ran: checks %d, applies %d", own.checks, own.applies)
	}
	if replacedAtApply != "new binary" || helperAtApply != "new helper" || recordAtApply == "" {
		t.Fatalf("at apply: binary %q, helper %q, record %q", replacedAtApply, helperAtApply, recordAtApply)
	}
	if members := readArchive(t, report.Backup); members["bin/gpuworks"] != "old binary" || members["data/gpuworks.db"] != "old database" {
		t.Fatalf("snapshot = %v", members)
	}
	if _, ok := recordOf(t, h); ok {
		t.Fatal("a successful upgrade left the pending-install record")
	}
	if entries := historyOf(t, h); len(entries) != 1 || entries[0].Result != "ok" || entries[0].ReleaseID != "v2.0.0" {
		t.Fatalf("history = %+v", entries)
	}
	logs, _ := filepath.Glob(filepath.Join(h.layout.LogsDir, "service-stopped-steps-*.log"))
	if len(logs) != 1 {
		t.Fatalf("steps' logs = %v", logs)
	}
	for _, call := range h.run.calls {
		if strings.Contains(call.String(), ServiceStoppedStepsCommand+" check") || strings.Contains(call.String(), ServiceStoppedStepsCommand+" apply") {
			if f, ok := call.Stderr.(*os.File); !ok || f.Name() != logs[0] {
				t.Fatalf("%s: stderr = %v, want the steps' log", call, call.Stderr)
			}
		}
	}
	// apply runs as this process, in a process group of its own (As).
	for _, call := range h.run.calls {
		if call.String() == h.applyCommand() && (call.As == nil || call.Dir != h.layout.DataDir) {
			t.Fatalf("apply = %+v", call)
		}
	}
}

// A staged release that does not answer the protocol (the community build,
// an enterprise build from before it, a version that fails or prints no
// JSON) has no steps: no check is asked, and the archive's helper goes in
// place with the binary as on any upgrade.
func TestUpgradeToAReleaseWithoutTheProtocolIsTodaysUpgrade(t *testing.T) {
	for name, version := range map[string]string{
		"unknown subcommand": "",
		"prints the usage":   "usage: gpuworks <subcommand>\n",
		"prints a number":    "1\n",
	} {
		t.Run(name, func(t *testing.T) {
			h, archive, _ := stepsUpgrade(t)
			h.stagedSteps(version, "")
			report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
			if err != nil || report.RolledBack {
				t.Fatalf("upgrade = %+v, %v", report, err)
			}
			if h.run.ran(h.stagedCheckCommand()) {
				t.Fatalf("check was asked of a release without the protocol: %v", h.run.executed())
			}
			// The helper goes with the release it ships in, steps or not
			// (docs/adr/0108 decision 2, amended 2026-12-04).
			if got := readFile(t, filepath.Join(h.layout.Dir, helperName)); got != "new helper" {
				t.Fatalf("helper = %q, want the archive's", got)
			}
			if _, err := os.Stat(filepath.Join(h.layout.TmpDir(), helperName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the staged helper was left behind: %v", err)
			}
		})
	}
}

// pending false: the steps have nothing to do, so the upgrade is today's,
// rollback included.
func TestUpgradeWhoseStagedStepsHaveNoWorkRollsBackAsBefore(t *testing.T) {
	h, archive, _ := stepsUpgrade(t)
	h.stagedSteps(protocolOne, pendingAnswer(t, false))
	h.healthErr = errors.New("connection refused")
	report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	if err == nil || !report.RolledBack {
		t.Fatalf("upgrade = %+v, %v; want today's rollback", report, err)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q", got)
	}
	if h.run.ran(h.applyCommand()) {
		t.Fatal("apply ran for steps without work")
	}
}

// The answers a release that speaks the protocol may not give: each is a
// StagedStepsError, and nothing was changed.
func TestUpgradeRefusesAStagedReleaseWhoseStepsCannotBeRead(t *testing.T) {
	cases := map[string]struct {
		version, check    string
		crash             error
		refusal, answered bool
		checkAsked        bool
	}{
		"unknown protocol":         {version: `{"protocol":2}` + "\n"},
		"protocol not an integer":  {version: `{"protocol":"1"}` + "\n"},
		"protocol missing":         {version: `{"pending":true}` + "\n"},
		"check crashes":            {version: protocolOne, crash: errors.New("signal: segmentation fault"), checkAsked: true},
		"check prints no JSON":     {version: protocolOne, check: "panic: runtime error\n", checkAsked: true},
		"check prints half a line": {version: protocolOne, check: `{"pending":tr` + "\n", checkAsked: true},
		"check answers nothing":    {version: protocolOne, check: "{}\n", checkAsked: true},
		// A Go panic exits 2, like a usage the binary does not know: what
		// it printed is no refusal, nor is a refusal with exit status 0.
		"check panics after a refusal": {version: protocolOne, crash: exitError(2), refusal: true, checkAsked: true},
		"check refuses with status 0":  {version: protocolOne, check: `{"code":"X","message":"x"}` + "\n", checkAsked: true},
		"check exits 1 with an answer": {version: protocolOne, crash: exitError(1), answered: true, checkAsked: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h, archive, _ := stepsUpgrade(t)
			h.stagedSteps(tc.version, tc.check)
			check := h.stagedCheckCommand()
			if tc.crash != nil {
				h.run.fail[check] = tc.crash
				switch {
				case tc.refusal:
					h.run.printed[check] = `{"code":"X","message":"x"}` + "\n"
				case tc.answered:
					h.run.printed[check] = pendingAnswer(t, true)
				default:
					h.run.printed[check] = `{"pend`
				}
			}
			_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
			var staged *StagedStepsError
			if !errors.As(err, &staged) || staged.Release != "v2.0.0" || !strings.Contains(err.Error(), "install --dir") || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("err = %v", err)
			}
			if asked := h.run.ran(check); asked != tc.checkAsked {
				t.Fatalf("check asked = %v, want %v", asked, tc.checkAsked)
			}
			assertUpgradeChangedNothing(t, h)
		})
	}
}

// A refusal of the staged check reaches the operator with the step's code,
// unchanged, and nothing was changed.
func TestUpgradePassesOnTheStagedChecksRefusal(t *testing.T) {
	h, archive, _ := stepsUpgrade(t)
	h.stagedSteps(protocolOne, answer(t, StepsAnswer{Code: "DATABASE_CONVERSION_MASTER_KEY_MISSING", Params: map[string]any{"path": "/x/master.key"}, Message: "master.key is missing"}))
	check := h.stagedCheckCommand()
	h.run.fail[check] = exitError(1)
	h.run.printed[check] = answer(t, StepsAnswer{Code: "DATABASE_CONVERSION_MASTER_KEY_MISSING", Params: map[string]any{"path": "/x/master.key"}, Message: "master.key is missing"})
	_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != "DATABASE_CONVERSION_MASTER_KEY_MISSING" || product.Params()["path"] != "/x/master.key" {
		t.Fatalf("err = %v, want the step's code", err)
	}
	if !strings.Contains(err.Error(), "master.key is missing") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err = %v", err)
	}
	assertUpgradeChangedNothing(t, h)
}

// A staged helper that is not for this machine is refused at staging.
func TestUpgradeRefusesAStagedHelperForAnotherMachine(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.offline()
	archive := h.writeArchiveWith("v2.0.0", map[string]string{binaryName: "new binary", helperName: string(elfHeader(foreignMachine(t)))})
	h.installer.WithServiceStoppedSteps(&fakeStoppedStep{t: t, h: h})
	_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	if err == nil || !strings.Contains(err.Error(), helperName) || !strings.Contains(err.Error(), "not for this") {
		t.Fatalf("err = %v", err)
	}
	assertUpgradeChangedNothing(t, h)
}

// After the snapshot the staged check runs again; a refusal then removes
// the snapshot, starts the previous service again, and leaves a console
// upgrade marker as it was.
func TestUpgradeChecksTheStagedStepsAgainAfterTheSnapshot(t *testing.T) {
	h, archive, _ := stepsUpgrade(t)
	h.stagedSteps(protocolOne, pendingAnswer(t, true))
	marker := `{"from":"v0.9.0","to":"v1.0.0","backup":"/b/v0.9.0.tar.gz","started_at":"2026-01-01T00:00:00Z","starts":1}` + "\n"
	writeFile(t, h.layout.PendingUpgradePath(), marker, 0o600)
	check := h.stagedCheckCommand()
	refusal := answer(t, StepsAnswer{Code: "DATABASE_CONVERSION_DISK_SPACE", Message: "not enough space"})
	h.run.on = func(cmd Command) {
		if cmd.String() == "sudo systemctl stop gpuworks" {
			h.run.fail[check] = exitError(1)
			h.run.printed[check] = refusal
		}
	}
	_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	if code, _ := productCode(err); code != "DATABASE_CONVERSION_DISK_SPACE" || !strings.Contains(err.Error(), "checked again after the snapshot") {
		t.Fatalf("err = %v", err)
	}
	if backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz")); len(backups) != 0 {
		t.Fatalf("the snapshot was kept: %v", backups)
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the previous service was not started again: %v", h.run.executed())
	}
	if got := readFile(t, h.layout.PendingUpgradePath()); got != marker {
		t.Fatalf("marker = %q, want it byte for byte", got)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q", got)
	}
	if _, ok := recordOf(t, h); ok {
		t.Fatal("the record was written")
	}
}

func productCode(err error) (string, map[string]any) {
	var product *messages.ProductError
	if errors.As(err, &product) {
		return product.Code(), product.Params()
	}
	return "", nil
}

// A failed apply leaves the service stopped and is not rolled back: the
// snapshot holds the database before the steps, and putting it back beside
// what they wrote would refuse the next conversion. The error names the
// snapshot and the install of the new archive, carries the step's code,
// the history records a failure not rolled back, and the record's database
// fingerprint is refreshed so that install keeps the same snapshot.
func TestUpgradeHeldWhenTheStepsFail(t *testing.T) {
	h, archive, own := stepsUpgrade(t)
	h.stagedSteps(protocolOne, pendingAnswer(t, true))
	h.run.fail[h.applyCommand()] = exitError(1)
	h.run.printed[h.applyCommand()] = answer(t, StepsAnswer{Code: "DATABASE_CONVERSION_FAILED", Message: "import failed; follow recovery.txt"})
	h.run.on = func(cmd Command) {
		if cmd.String() == h.applyCommand() {
			// The steps migrated the source before they failed.
			writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "migrated database", 0o600)
		}
	}
	report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	var held *UpgradeHeldError
	if !errors.As(err, &held) || held.Release != "v2.0.0" || held.Backup != report.Backup || report.RolledBack {
		t.Fatalf("upgrade = %+v, %v", report, err)
	}
	if code, _ := productCode(err); code != "DATABASE_CONVERSION_FAILED" {
		t.Fatalf("code = %q in %v", code, err)
	}
	if !strings.Contains(err.Error(), report.Backup) || !strings.Contains(err.Error(), "install --dir") || strings.Contains(err.Error(), "run upgrade") {
		t.Fatalf("err = %v", err)
	}
	if h.run.ranInOrder(h.applyCommand(), "sudo systemctl restart gpuworks") || h.run.ranInOrder(h.applyCommand(), "sudo systemctl start gpuworks") {
		t.Fatalf("the service was started after the steps failed: %v", h.run.executed())
	}
	if got := readFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db")); got != "migrated database" {
		t.Fatalf("the snapshot was restored over the steps' work: %q", got)
	}
	if got := readFile(t, h.layout.Binary()); got != "new binary" {
		t.Fatalf("binary = %q", got)
	}
	entries := historyOf(t, h)
	if len(entries) != 1 || entries[0].Result != "failed" || entries[0].RolledBack || entries[0].Backup != report.Backup {
		t.Fatalf("history = %+v", entries)
	}
	record, ok := recordOf(t, h)
	if !ok || record.Snapshot != report.Backup || record.Data != (&Installer{layout: h.layout}).dataFingerprint() {
		t.Fatalf("record = %+v, want the snapshot with the database as the failure left it", record)
	}

	// The operator fixes the cause and runs the new archive's install: it
	// keeps the same snapshot as its way back and takes no other.
	h.installSelf("new binary")
	own.pending = true
	req := h.quiet()
	req.Addr, req.AddrSet = "", false
	req.ServiceUser = DefaultServiceUser
	if _, err := h.installer.Install(context.Background(), req); err != nil {
		t.Fatalf("install: %v", err)
	}
	if backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz")); len(backups) != 1 || backups[0] != report.Backup {
		t.Fatalf("snapshots after install = %v, want only %s", backups, report.Backup)
	}
	if !strings.Contains(h.out.String(), "the way back is "+report.Backup) {
		t.Fatalf("install did not name the upgrade's snapshot: %s", h.out.String())
	}
}

// A release that runs its steps but then does not start is held the same
// way: no rollback, the record kept.
func TestUpgradeHeldWhenTheReleaseDoesNotStartAfterItsSteps(t *testing.T) {
	h, archive, _ := stepsUpgrade(t)
	h.stagedSteps(protocolOne, pendingAnswer(t, true))
	h.installedApplies(answer(t, StepsAnswer{Done: true}))
	h.healthErr = errors.New("connection refused")
	report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	var held *UpgradeHeldError
	if !errors.As(err, &held) || report.RolledBack || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("upgrade = %+v, %v", report, err)
	}
	if got := readFile(t, h.layout.Binary()); got != "new binary" {
		t.Fatalf("binary = %q", got)
	}
	if _, ok := recordOf(t, h); !ok {
		t.Fatal("the record was dropped")
	}
}

// A helper changed after it was staged is not put in place.
func TestUpgradeRefusesAHelperChangedAfterStaging(t *testing.T) {
	h, archive, _ := stepsUpgrade(t)
	h.stagedSteps(protocolOne, pendingAnswer(t, true))
	h.run.on = func(cmd Command) {
		if cmd.String() == "sudo systemctl stop gpuworks" {
			writeFile(t, filepath.Join(h.layout.upgradeStagingDir(), helperName), "another helper", 0o755)
		}
	}
	_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	var held *UpgradeHeldError
	if !errors.As(err, &held) || !strings.Contains(err.Error(), "changed after it was unpacked") {
		t.Fatalf("err = %v", err)
	}
	if h.run.ran(h.applyCommand()) {
		t.Fatal("apply ran with a helper that was changed")
	}
	if _, err := os.Stat(filepath.Join(h.layout.Dir, helperName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the changed helper was installed: %v", err)
	}
}

// Over the replicated database a release must keep it in its upgrade
// snapshot (console upgrade protocol 2); protocol 1, or no answer, is
// refused before anything changes. Protocol 2 goes ahead.
func TestUpgradeOverTheReplicaNeedsATargetThatSnapshotsIt(t *testing.T) {
	for name, tc := range map[string]struct {
		protocol string
		refused  bool
	}{
		"protocol 1":    {"1\n", true},
		"no answer":     {"", true},
		"protocol 2":    {"2\n", false},
		"a later one":   {"3\n", false},
		"not a number":  {"two\n", true},
		"replica gated": {"0\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			h, archive, _ := stepsUpgrade(t)
			h.replicaOnly()
			h.stagedSteps("", "")
			for _, bin := range h.stagedBinaryPaths() {
				key := bin + " " + ConsoleUpgradeProtocolCommand
				delete(h.run.output, key)
				if tc.protocol != "" {
					h.run.output[key] = tc.protocol
				} else {
					h.run.fail[key] = exitError(2)
				}
			}
			_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
			var target *ReplicaTargetError
			if tc.refused {
				if !errors.As(err, &target) || target.Required != 2 || !strings.Contains(err.Error(), "nothing was changed") {
					t.Fatalf("err = %v", err)
				}
				if got := readFile(t, h.layout.Binary()); got != "old binary" || h.run.ran("sudo systemctl stop gpuworks") {
					t.Fatalf("binary %q, commands %v", got, h.run.executed())
				}
				return
			}
			if err != nil {
				t.Fatalf("upgrade: %v", err)
			}
		})
	}
}

// A console upgrade still waiting for its confirmation is superseded when
// the upgrade writes its record: the marker goes, so that no start counts
// against it after the conversion, and the history names its snapshot, the
// last release that ran. A marker left for another release goes silently.
func TestUpgradeWithStepsSupersedesAnUnconfirmedConsoleUpgrade(t *testing.T) {
	for name, to := range map[string]string{"unconfirmed": "v1.0.0", "stale": "v0.8.0"} {
		t.Run(name, func(t *testing.T) {
			h, archive, _ := stepsUpgrade(t)
			h.stagedSteps(protocolOne, pendingAnswer(t, true))
			h.installedApplies(answer(t, StepsAnswer{Done: true}))
			writeFile(t, h.layout.PendingUpgradePath(), `{"attempt":"a-1","from":"v0.9.0","to":"`+to+`","backup":"/b/v0.9.0.tar.gz","by":"admin","started_at":"2026-01-01T00:00:00Z","starts":1}`, 0o600)
			if _, err := h.installer.Upgrade(context.Background(), archiveReq(archive)); err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			if _, err := os.Stat(h.layout.PendingUpgradePath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the marker was kept: %v", err)
			}
			entries := historyOf(t, h)
			superseded := len(entries) == 2 && entries[0].Result == "failed" && entries[0].Backup == "/b/v0.9.0.tar.gz" &&
				entries[0].Attempt == "a-1" && entries[0].Error == "superseded by `upgrade`"
			if (to == "v1.0.0") != superseded {
				t.Fatalf("history = %+v", entries)
			}
			if said := strings.Contains(h.out.String(), "an earlier way back: /b/v0.9.0.tar.gz"); said != (to == "v1.0.0") {
				t.Fatalf("output = %s", h.out.String())
			}
		})
	}
}

// The build's error-code mapping reaches the install history; without one
// the history is what it always was.
func TestUpgradeHistoryCarriesTheBuildsCode(t *testing.T) {
	h, archive, _ := stepsUpgrade(t)
	h.stagedSteps(protocolOne, pendingAnswer(t, true))
	h.installedApplies(answer(t, StepsAnswer{Done: true}))
	h.healthErr = errors.New("connection refused")
	h.installer.WithErrorCodes(func(err error) error {
		var held *UpgradeHeldError
		if errors.As(err, &held) {
			return messages.WrapProductError("SERVER_UPGRADE_HELD", err.Error(), map[string]any{"backup": held.Backup}, err)
		}
		return err
	})
	_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	var held *UpgradeHeldError
	if !errors.As(err, &held) {
		t.Fatalf("err = %v", err)
	}
	entries := historyOf(t, h)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Error, "SERVER_UPGRADE_HELD: upgrade to v2.0.0 failed") {
		t.Fatalf("history = %+v", entries)
	}
}
