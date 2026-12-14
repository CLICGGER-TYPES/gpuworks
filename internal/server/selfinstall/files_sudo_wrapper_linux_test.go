//go:build linux

package selfinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/sudowrappertest"
)

// privilegedWrite runs the installer's privileged atomic write of content to
// target through runner: writePrivileged as installs and upgrades call it,
// stage, script, confirmation and cleanup included.
func privilegedWrite(t *testing.T, runner ExecRunner, target string, content string) error {
	t.Helper()
	// A parent only this account can write, as the installer requires.
	if err := os.Chmod(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	layout := NewLayout(filepath.Dir(target), "", "")
	layout.UnitDir = t.TempDir() // never inspect a real host service definition
	installer := New(layout, Deps{Run: runner, Euid: func() int { return 1000 }, HasBinary: func(name string) bool { return name == SudoProgram }}, nil)
	return installer.writePrivileged(context.Background(), target, strings.NewReader(content), int64(len(content)), 0o644)
}

// stagesLeft lists the private stages a privileged write left in dir.
func stagesLeft(t *testing.T, dir string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, privilegedStagePrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// The fixture reproduces the field failure: the wrapper on PATH runs the
// privileged write's script as an empty one, which exits 0 and writes
// nothing. With sudo looked up on PATH, as before GWKS-816, the write is
// refused because the closing line is missing; nothing is written and the
// stage is cleaned.
func TestPrivilegedWriteThroughASudoWrapperIsRefused(t *testing.T) {
	h := sudowrappertest.Install(t)
	target := filepath.Join(t.TempDir(), "config.yaml")
	err := privilegedWrite(t, ExecRunner{Euid: func() int { return 1000 }, SudoPath: "sudo"}, target, "listen: 8800\n")
	if !errors.Is(err, ErrPrivilegedStepUnconfirmed) {
		t.Fatalf("write through the wrapper = %v, want ErrPrivilegedStepUnconfirmed", err)
	}
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorPrivilegedStepUnconfirmed {
		t.Fatalf("write through the wrapper = %v, want code %s", err, messages.ErrorPrivilegedStepUnconfirmed)
	}
	if step := product.Params()["step"]; step != "gpuworks-atomic-write" {
		t.Fatalf("params = %v, want the step the write runs", product.Params())
	}
	if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the empty run wrote %s: %v", target, statErr)
	}
	if left := stagesLeft(t, filepath.Dir(target)); len(left) != 0 {
		t.Fatalf("stages left behind: %v", left)
	}
	if !strings.Contains(h.Calls(t, h.WrapperLog), "sh -c ") {
		t.Fatalf("the wrapper on PATH did not run the script: %q", h.Calls(t, h.WrapperLog))
	}
}

// The installer's own runner goes through sudo by its absolute path, so the
// wrapper on PATH never runs and the write lands.
func TestPrivilegedWriteBypassesASudoWrapperOnPath(t *testing.T) {
	h := sudowrappertest.Install(t)
	target := filepath.Join(t.TempDir(), "config.yaml")
	if err := privilegedWrite(t, ExecRunner{Euid: func() int { return 1000 }, SudoPath: h.Real}, target, "listen: 8800\n"); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(target); err != nil || string(raw) != "listen: 8800\n" {
		t.Fatalf("target = %q, %v", raw, err)
	}
	if left := stagesLeft(t, filepath.Dir(target)); len(left) != 0 {
		t.Fatalf("stages left behind: %v", left)
	}
	if calls := h.Calls(t, h.WrapperLog); calls != "" {
		t.Fatalf("the wrapper on PATH ran: %q", calls)
	}
	// mktemp for the stage, the script, rm of the stage.
	if calls := h.Calls(t, h.RealLog); calls != "mktemp\nsh\nrm\n" {
		t.Fatalf("real sudo calls = %q", calls)
	}
	if (ExecRunner{}).sudo() != "/usr/bin/sudo" {
		t.Fatalf("the production runner's sudo is %q", (ExecRunner{}).sudo())
	}
}

// emptiedScriptRunner hands privileged commands on to Runner with the script
// of `sh -c SCRIPT` emptied: what the toolset's wrapper (package sudowrappertest)
// makes of a script that contains a single quote.
type emptiedScriptRunner struct{ Runner }

func (r emptiedScriptRunner) empty(cmd Command) Command {
	if cmd.Sudo && cmd.Path == "sh" && len(cmd.Args) > 1 && cmd.Args[0] == "-c" {
		cmd.Args = append([]string{"-c", ""}, cmd.Args[2:]...)
	}
	return cmd
}
func (r emptiedScriptRunner) Run(ctx context.Context, cmd Command) error {
	return r.Runner.Run(ctx, r.empty(cmd))
}
func (r emptiedScriptRunner) Output(ctx context.Context, cmd Command) (string, error) {
	return r.Runner.Output(ctx, r.empty(cmd))
}

// The shared-root configuration's two other privileged scripts, the
// compatibility alias and the restored configuration, go through the same
// confirmation: run as given they publish, run with their script emptied
// they are refused and publish nothing. (The restore script contains single
// quotes, so the toolset's wrapper empties it; the alias script has none
// today and passes the wrapper, and is confirmed all the same.)
func TestSharedConfigPrivilegedScriptsRequireTheirClosingLine(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an ordinary caller, for whom the 0555 shared root refuses the direct write")
	}
	steps := []struct {
		name    string
		prepare func(t *testing.T, root string)
		run     func(ctx context.Context, i *Installer) error
		target  func(root string) string
		check   func(t *testing.T, path string)
	}{
		{
			name:   "config alias",
			run:    func(ctx context.Context, i *Installer) error { return i.publishSharedConfigAlias(ctx) },
			target: func(root string) string { return filepath.Join(root, "server.yaml") },
			check: func(t *testing.T, path string) {
				if link, err := os.Readlink(path); err != nil || link != sharedConfigAlias {
					t.Fatalf("alias = %q, %v", link, err)
				}
			},
		},
		{
			name: "config restore",
			prepare: func(t *testing.T, root string) {
				private := filepath.Join(root, sharedConfigDirectory)
				if err := os.Mkdir(private, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(private, 0o755) })
			},
			run: func(ctx context.Context, i *Installer) error {
				return i.restoreSharedConfigAbsent(ctx, []byte("listen: 8800\n"), 0o640)
			},
			target: func(root string) string { return filepath.Join(root, sharedConfigDirectory, "server.yaml") },
			check: func(t *testing.T, path string) {
				if raw := readFile(t, path); raw != "listen: 8800\n" {
					t.Fatalf("restored = %q", raw)
				}
			},
		},
	}
	for _, step := range steps {
		for _, emptied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/emptied=%t", step.name, emptied), func(t *testing.T) {
				root, _ := withSharedRoot(t)
				h := newHarness(t, root)
				if step.prepare != nil {
					step.prepare(t, root)
				}
				var runner Runner = &sharedConfigRunner{fakeRunner: h.run, root: root}
				if emptied {
					runner = emptiedScriptRunner{runner}
				}
				h.installer.deps.Run = runner
				if err := os.Chmod(root, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
				err := step.run(context.Background(), h.installer)
				target := step.target(root)
				if !emptied {
					if err != nil {
						t.Fatal(err)
					}
					step.check(t, target)
				} else {
					if !errors.Is(err, ErrPrivilegedStepUnconfirmed) {
						t.Fatalf("emptied script = %v, want ErrPrivilegedStepUnconfirmed", err)
					}
					if _, statErr := os.Lstat(target); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("the empty run published %s: %v", target, statErr)
					}
				}
				if left := stagesLeft(t, filepath.Dir(target)); len(left) != 0 {
					t.Fatalf("stages left behind: %v", left)
				}
			})
		}
	}
}
