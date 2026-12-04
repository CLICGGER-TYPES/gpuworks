package extmodule

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cli"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
)

// What signals do to acme's upgrade while its conversion runs, with real
// processes (docs/adr/0093 amendment R2). The upgrade runs in a child of
// this test binary (the upgrader): acme's installer from cli.Options, under
// cli.CommandContext and the production signal handling, so a signal it does
// not hold ends it. Its `service-stopped-steps apply` is a real subprocess
// in a process group of its own.

const upgraderEnv = "GPUWORKS_EXTMODULE_UPGRADER"

// upgraderSpec is what the upgrader is told: the installation, the archive,
// and where to write what happened.
type upgraderSpec struct {
	Dir, UnitDir, LaunchdDir string
	Archive                  string
	Result                   string
}

// upgraderResult is what the upgrader writes before it exits.
type upgraderResult struct {
	Err      string
	Backup   string
	Commands []string
}

// runUpgrader is the upgrader: it runs acme's upgrade and exits 0 when it
// succeeded, 1 when it failed.
func runUpgrader(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	var spec upgraderSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	layout := selfinstall.NewLayout(spec.Dir, "", "")
	layout.UnitDir, layout.LaunchdDir = spec.UnitDir, spec.LaunchdDir
	f := conversionFixtureFor(layout, spec.Archive, acmeOptions())
	report, upgradeErr := f.upgradeUnder(cli.CommandContext())
	result := upgraderResult{Backup: report.Backup, Commands: f.run.cmds}
	if upgradeErr != nil {
		result.Err = upgradeErr.Error()
	}
	out, _ := json.Marshal(result)
	if err := os.WriteFile(spec.Result, out, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	fmt.Fprint(os.Stderr, f.err.String())
	if upgradeErr != nil {
		return 1
	}
	return 0
}

// startUpgrader starts acme's upgrade of f's installation in a child, with
// a conversion that waits (acme-hold-apply), and returns the child and the
// pid of the `service-stopped-steps apply` it is waiting on.
func startUpgrader(t *testing.T, f *conversionFixture) (*exec.Cmd, *strings.Builder, string, int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.layout.DataDir, acmeHoldApply), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	spec := upgraderSpec{Dir: f.layout.Dir, UnitDir: f.layout.UnitDir, LaunchdDir: f.layout.LaunchdDir, Archive: f.archive, Result: filepath.Join(dir, "result.json")}
	raw, _ := json.Marshal(spec)
	specPath := filepath.Join(dir, "spec.json")
	if err := os.WriteFile(specPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(self)
	child.Env = append(os.Environ(), upgraderEnv+"="+specPath)
	output := &strings.Builder{}
	child.Stdout, child.Stderr = output, output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	applying := filepath.Join(f.layout.DataDir, acmeApplying)
	deadline := time.Now().Add(time.Minute)
	for {
		if raw, err := os.ReadFile(applying); err == nil && len(raw) > 0 {
			pid, err := strconv.Atoi(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			return child, output, spec.Result, pid
		}
		if raw, err := os.ReadFile(spec.Result); err == nil {
			t.Fatalf("the upgrade ended before the conversion started: %s\n%s", raw, output)
		}
		if time.Now().After(deadline) {
			logs, _ := filepath.Glob(filepath.Join(f.layout.LogsDir, "service-stopped-steps-*.log"))
			var steps string
			for _, l := range logs {
				steps += read(t, l)
			}
			t.Fatalf("the conversion never started:\n%s\nsteps' log:\n%s", output, steps)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readResult(t *testing.T, path string) upgraderResult {
	t.Helper()
	var result upgraderResult
	if err := json.Unmarshal([]byte(read(t, path)), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// A Ctrl-C, or many signals of each kind, sent to acme's upgrade while its
// conversion runs: the upgrade lives on, the conversion finishes, the new
// release starts, and the upgrade reports and records success.
//
//	go test ./internal/testenv/extmodule/ -run TestAcmeUpgradeSurvivesSignalsDuringTheConversion
func TestAcmeUpgradeSurvivesSignalsDuringTheConversion(t *testing.T) {
	for name, sigs := range map[string][]syscall.Signal{
		"one Ctrl-C":   {syscall.SIGINT},
		"many signals": {syscall.SIGINT, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGTERM},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConversionFixture(t, acmeOptions())
			child, output, resultPath, applyPID := startUpgrader(t, f)
			for _, sig := range sigs {
				if err := child.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
			}
			// The terminal's signals do not reach the conversion either:
			// it is in a group of its own.
			if pgid, err := syscall.Getpgid(applyPID); err != nil || pgid != applyPID {
				t.Fatalf("apply's process group = %d, %v; want its own (%d)", pgid, err, applyPID)
			}
			if err := os.WriteFile(filepath.Join(f.layout.DataDir, acmeContinue), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := child.Wait(); err != nil {
				t.Fatalf("the upgrade ended with %v after %v:\n%s", err, sigs, output)
			}
			result := readResult(t, resultPath)
			if result.Err != "" {
				t.Fatalf("upgrade: %s", result.Err)
			}
			if !exists(filepath.Join(f.layout.DataDir, "gpuworks.db.dqlite", "converted")) {
				t.Fatal("the conversion did not finish")
			}
			started := false
			for _, c := range result.Commands {
				started = started || c == "sudo systemctl restart gpuworks"
			}
			if !started {
				t.Fatalf("the new release was not started: %v", result.Commands)
			}
			if entries := history(t, f.layout); len(entries) != 1 || entries[0].Result != "ok" {
				t.Fatalf("history = %+v", entries)
			}
		})
	}
}

// SIGTERM to apply's process group, the documented way to stop a
// conversion: apply stops its steps and refuses, and the upgrade is held,
// not rolled back. The history records it, the record keeps the snapshot
// as the way back with the database as the stopped conversion left it, and
// the snapshot still holds the installation from before.
func TestAcmeUpgradeStoppedThroughApplysProcessGroupIsHeld(t *testing.T) {
	f := newConversionFixture(t, acmeOptions())
	child, output, resultPath, applyPID := startUpgrader(t, f)
	if err := syscall.Kill(-applyPID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := child.Wait()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("the upgrade ended with %v:\n%s", err, output)
	}
	result := readResult(t, resultPath)
	if !strings.Contains(result.Err, "was not rolled back") || !strings.Contains(result.Err, "acme conversion did not finish") || !strings.Contains(result.Err, result.Backup) {
		t.Fatalf("upgrade: %s", result.Err)
	}
	for _, c := range result.Commands {
		if c == "sudo systemctl restart gpuworks" {
			t.Fatalf("the service was started after a stopped conversion: %v", result.Commands)
		}
	}
	entries := history(t, f.layout)
	if len(entries) != 1 || entries[0].Result != "failed" || entries[0].RolledBack || !strings.HasPrefix(entries[0].Error, "ACME_SERVER_UPGRADE_HELD: ") {
		t.Fatalf("history = %+v", entries)
	}
	var record struct{ Snapshot, Data string }
	if err := json.Unmarshal([]byte(read(t, filepath.Join(f.layout.DataDir, ".gpuworks-pending-install.json"))), &record); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(read(t, filepath.Join(f.layout.DataDir, "gpuworks.db"))))
	if record.Snapshot != result.Backup || !strings.Contains(record.Data, "gpuworks.db:"+hex.EncodeToString(sum[:])+";") {
		t.Fatalf("record = %+v, want the snapshot %s and the database as the conversion left it", record, result.Backup)
	}
	if members := snapshot(t, result.Backup); members["data/gpuworks.db"] != "sqlite database" {
		t.Fatalf("the snapshot = %v", members)
	}
}
