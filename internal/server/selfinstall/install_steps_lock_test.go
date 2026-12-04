package selfinstall

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// What a build with stopped-service steps adds to install (docs/adr/0093
// amendment R3): the upgrade lock, and superseding a console upgrade.

// A build with steps takes the upgrade lock for install: an upgrade or a
// console staging in progress refuses it before anything is checked.
func TestInstallWithStepsTakesTheUpgradeLock(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	other := New(h.layout, h.deps, h.io)
	unlock, err := other.lockUpgrade(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	_, err = h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "another gpuworks upgrade is already running") {
		t.Fatalf("err = %v", err)
	}
	if step.checks != 0 || h.run.ran("sudo systemctl stop gpuworks") || readFile(t, h.layout.Binary()) != "old binary" {
		t.Fatalf("checks %d, commands %v", step.checks, h.run.executed())
	}
}

// Install without steps (the community build) does not take it.
func TestInstallWithoutStepsDoesNotTakeTheUpgradeLock(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.installSelf("new binary")
	unlock, err := New(h.layout, h.deps, h.io).lockUpgrade(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	req := h.quiet()
	req.Addr, req.AddrSet = "", false
	h.mustInstall(req)
}

// An install with work supersedes an unconfirmed console upgrade the same
// way; one without work leaves the marker alone.
func TestInstallWithStepsSupersedesAnUnconfirmedConsoleUpgrade(t *testing.T) {
	for name, pending := range map[string]bool{"with work": true, "without work": false} {
		t.Run(name, func(t *testing.T) {
			step := &fakeStoppedStep{pending: pending}
			h, req := existingWithStep(t, step)
			marker := `{"from":"v0.9.0","to":"v1.0.0","backup":"/b/v0.9.0.tar.gz","started_at":"2026-01-01T00:00:00Z","starts":4}` + "\n"
			writeFile(t, h.layout.PendingUpgradePath(), marker, 0o600)
			h.mustInstall(req)
			_, statErr := os.Stat(h.layout.PendingUpgradePath())
			entries := historyOf(t, h)
			if pending {
				if !errors.Is(statErr, os.ErrNotExist) || len(entries) == 0 || entries[0].Error != "superseded by `install`" || entries[0].Backup != "/b/v0.9.0.tar.gz" {
					t.Fatalf("marker %v, history %+v", statErr, entries)
				}
				return
			}
			if got := readFile(t, h.layout.PendingUpgradePath()); got != marker {
				t.Fatalf("an install without work changed the marker: %q", got)
			}
		})
	}
}
