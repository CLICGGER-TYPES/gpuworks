package selfinstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// deadlineRunner records the deadline each command ran under.
type deadlineRunner struct {
	*fakeRunner
	deadlines map[string]time.Duration
}

func (r *deadlineRunner) note(ctx context.Context, cmd Command) {
	if d, ok := ctx.Deadline(); ok {
		r.deadlines[cmd.String()] = time.Until(d)
	} else {
		r.deadlines[cmd.String()] = -1
	}
}

func (r *deadlineRunner) Run(ctx context.Context, cmd Command) error {
	r.note(ctx, cmd)
	return r.fakeRunner.Run(ctx, cmd)
}

func (r *deadlineRunner) Output(ctx context.Context, cmd Command) (string, error) {
	r.note(ctx, cmd)
	return r.fakeRunner.Output(ctx, cmd)
}

// The staged release's answers are bounded: version and check run under a
// deadline, apply (the conversion) under none, and only the end of what a
// flooding binary prints is kept.
func TestStagedStepCommandsAreBounded(t *testing.T) {
	h, archive, _ := stepsUpgrade(t)
	flood := strings.Repeat("x", 3*stepsOutputLimit) + "\n" + pendingAnswer(t, true)
	h.stagedSteps(protocolOne, flood)
	h.installedApplies(answer(t, StepsAnswer{Done: true}))
	runner := &deadlineRunner{fakeRunner: h.run, deadlines: map[string]time.Duration{}}
	h.installer.deps.Run = runner
	if _, err := h.installer.Upgrade(context.Background(), archiveReq(archive)); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if d := runner.deadlines[h.stagedVersionCommand()]; d <= 0 || d > stepsVersionTimeout {
		t.Fatalf("version deadline = %v", d)
	}
	if d := runner.deadlines[h.stagedCheckCommand()]; d <= stepsVersionTimeout || d > stepsCheckTimeout {
		t.Fatalf("check deadline = %v", d)
	}
	if d := runner.deadlines[h.applyCommand()]; d != -1 {
		t.Fatalf("apply deadline = %v, want none", d)
	}
	tail := &tailBuffer{limit: 8}
	for _, chunk := range []string{"abc", "defghij", "klmnopqrstuvwxyz", "12"} {
		_, _ = tail.Write([]byte(chunk))
	}
	if string(tail.buf) != "uvwxyz12" {
		t.Fatalf("tail = %q", tail.buf)
	}
}

// The step commands run as this process's own account, which names root as
// root (not the operator sudo ran it for), with the fixed environment.
func TestStepCommandsRunAsThisProcess(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.installer.deps.Euid = func() int { return 0 }
	if self := h.installer.stepsSelf(); self.Name != "root" || self.UID != 0 {
		t.Fatalf("self = %+v", self)
	}
	t.Setenv("SUDO_USER", "alice")
	if self := h.installer.stepsSelf(); self.Name != "root" {
		t.Fatalf("self under sudo = %+v", self)
	}
}

// A sudo that would ask for a password is refused before the service
// stops: the steps run out of the terminal's reach.
func TestStepsRefuseASudoThatWouldPrompt(t *testing.T) {
	prompt := errors.New("sudo: a password is required")
	t.Run("upgrade", func(t *testing.T) {
		h, archive, _ := stepsUpgrade(t)
		h.installer.deps.Euid = func() int { return os.Getuid() + 1 }
		h.stagedSteps(protocolOne, pendingAnswer(t, true))
		h.run.fail["sudo -n true"] = prompt
		_, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
		if err == nil || !strings.Contains(err.Error(), "sudo -v") || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("err = %v", err)
		}
		assertUpgradeChangedNothing(t, h)
	})
	t.Run("install", func(t *testing.T) {
		step := &fakeStoppedStep{pending: true}
		h, req := existingWithStep(t, step)
		h.installer.deps.Euid = func() int { return os.Getuid() + 1 }
		h.run.fail["sudo -n true"] = prompt
		_, err := h.installer.Install(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "sudo -v") || !strings.Contains(err.Error(), "changed nothing") {
			t.Fatalf("err = %v", err)
		}
		if step.applies != 0 || h.run.ran("sudo systemctl stop gpuworks") || readFile(t, h.layout.Binary()) != "old binary" {
			t.Fatalf("applies %d, commands %v", step.applies, h.run.executed())
		}
	})
	t.Run("root needs no sudo", func(t *testing.T) {
		h := newHarness(t, t.TempDir())
		h.installer.deps.Euid = func() int { return 0 }
		h.run.fail["sudo -n true"] = prompt
		if err := h.installer.refuseSudoPrompt(context.Background(), ServiceAccount{Name: "gpuworks", UID: 990}, "upgrade"); err != nil {
			t.Fatal(err)
		}
	})
}

// The snapshot is read back before the steps may change what it holds: a
// truncated archive, one without the master key, or one whose database is
// not the one on disk is refused.
func TestVerifySnapshot(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	path, err := h.installer.createBackup(context.Background(), "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.installer.verifySnapshot(path); err != nil {
		t.Fatalf("a good snapshot: %v", err)
	}
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "old database, written since", 0o600)
	if err := h.installer.verifySnapshot(path); err == nil || !strings.Contains(err.Error(), "gpuworks.db") {
		t.Fatalf("a database that changed: %v", err)
	}
	writeFile(t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "old database", 0o600)
	raw := []byte(readFile(t, path))
	writeFile(t, path, string(raw[:len(raw)/2]), 0o600)
	if err := h.installer.verifySnapshot(path); err == nil || !strings.Contains(err.Error(), "read the snapshot") {
		t.Fatalf("a truncated snapshot: %v", err)
	}
	writeFile(t, path, string(tarGz(t, map[string]string{"bin/gpuworks": "old binary", "data/gpuworks.db": "old database"})), 0o600)
	if err := h.installer.verifySnapshot(path); err == nil || !strings.Contains(err.Error(), "master.key") {
		t.Fatalf("a snapshot without the key: %v", err)
	}
}
