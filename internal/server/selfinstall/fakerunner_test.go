package selfinstall

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/selfinstall/selfinstalltest"
)

// fakeRunner records every command an install or upgrade runs and answers from
// canned results. Commands are keyed by the string an operator would type
// (including the "sudo" the runner would add), which is also what a test
// asserts on.
type fakeRunner struct {
	mu     sync.Mutex
	calls  []Command
	output map[string]string
	fail   map[string]error
	// printed is what a failing command prints on its stdout before it
	// fails (Run only).
	printed map[string]string
	// on runs for every command before its canned result, so a test can model a
	// service whose state changes as commands arrive.
	on func(cmd Command)
	// host, when set, carries out systemctl and the file commands on a
	// modelled systemd host instead (selfinstalltest.Host): their output
	// and errors are the host's, and a systemctl command it does not model
	// fails.
	host *selfinstalltest.Host
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{output: map[string]string{}, fail: map[string]error{}, printed: map[string]string{}}
}

// Run writes what the command prints to its Stdout, as ExecRunner does; a
// failing command prints what printed[cmd] holds (a crash after partial
// output).
func (r *fakeRunner) Run(ctx context.Context, cmd Command) error {
	if err := canceled(ctx, cmd); err != nil {
		return err
	}
	out, err := r.exec(ctx, cmd)
	if cmd.Stdout != nil {
		if err != nil {
			r.mu.Lock()
			out = r.printed[cmd.String()]
			r.mu.Unlock()
		}
		_, _ = io.WriteString(cmd.Stdout, out)
	}
	return err
}

// exec runs cmd, answering from the modelled host when one is set and
// handles it, and from the canned results otherwise.
func (r *fakeRunner) exec(_ context.Context, cmd Command) (string, error) {
	if r.host != nil {
		var stdin io.Reader
		if cmd.Stdin != nil {
			content, _ := io.ReadAll(cmd.Stdin)
			stdin, cmd.Stdin = bytes.NewReader(content), bytes.NewReader(content)
		}
		if err := r.failure(cmd); err != nil {
			r.record(cmd)
			return "", err
		}
		if out, handled, err := r.host.Exec(cmd.Path, cmd.Args, stdin); handled {
			r.record(cmd)
			// ExecRunner.Output trims what the command printed.
			return strings.TrimSpace(out), err
		}
	}
	// tee and rm act on the files they name, as the real commands do: the
	// systemd unit's presence is what later reads of the installation see.
	switch {
	case cmd.Path == "tee" && len(cmd.Args) == 1 && cmd.Stdin != nil && r.failure(cmd) == nil:
		content, _ := io.ReadAll(cmd.Stdin)
		cmd.Stdin = bytes.NewReader(content)
		if err := os.MkdirAll(filepath.Dir(cmd.Args[0]), 0o755); err == nil {
			_ = os.WriteFile(cmd.Args[0], content, 0o644)
		}
	case cmd.Path == "rm" && len(cmd.Args) == 2 && cmd.Args[0] == "-f" && r.failure(cmd) == nil:
		_ = os.Remove(cmd.Args[1])
	}
	r.record(cmd)
	if err := r.failure(cmd); err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if out, ok := r.output[cmd.String()]; ok {
		return out, nil
	}
	return r.output[normalizeArchiveProbeCmd(cmd.String())], nil
}

var archiveProbeRe = regexp.MustCompile(`/[^ \n"]*/gpuworks-archive-probe-[^/ \n"]+/`)

func normalizeArchiveProbeCmd(s string) string {
	return archiveProbeRe.ReplaceAllString(s, "<archive-probe>/")
}

// record adds cmd to the calls and runs the test's on.
func (r *fakeRunner) record(cmd Command) {
	r.mu.Lock()
	r.calls = append(r.calls, cmd)
	r.mu.Unlock()
	if r.on != nil {
		r.on(cmd)
	}
}

// failure looks up a canned failure. Keys match the whole command or a prefix
// of it ending on a word boundary, so a test can fail "sudo useradd" without
// spelling out the flags install happens to pass.
func (r *fakeRunner) failure(cmd Command) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	text := cmd.String()
	norm := normalizeArchiveProbeCmd(text)
	for key, err := range r.fail {
		if text == key || strings.HasPrefix(text, key+" ") ||
			norm == key || strings.HasPrefix(norm, key+" ") {
			return err
		}
	}
	return nil
}

func (r *fakeRunner) Output(ctx context.Context, cmd Command) (string, error) {
	if err := canceled(ctx, cmd); err != nil {
		return "", err
	}
	return r.exec(ctx, cmd)
}

// canceled is what ExecRunner gives for a command whose context is done:
// exec.CommandContext does not start it. The command is not recorded, since
// it never ran.
func canceled(ctx context.Context, cmd Command) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	return nil
}

// exitError is a command that ran and exited with that status, as
// *exec.ExitError reports it.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitError) ExitCode() int { return int(e) }

// ran reports whether a command matching prefix was executed. A prefix ending
// in " " matches a whole word, so "sudo systemctl stop" does not match
// "sudo systemctl stop-something".
func (r *fakeRunner) ran(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		text := call.String()
		norm := normalizeArchiveProbeCmd(text)
		if text == prefix || strings.HasPrefix(text, prefix+" ") ||
			norm == prefix || strings.HasPrefix(norm, prefix+" ") {
			return true
		}
	}
	return false
}

// ranInOrder reports whether the given prefixes appear in this relative order.
func (r *fakeRunner) ranInOrder(prefixes ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := 0
	for _, call := range r.calls {
		if next >= len(prefixes) {
			break
		}
		text := call.String()
		norm := normalizeArchiveProbeCmd(text)
		if text == prefixes[next] || strings.HasPrefix(text, prefixes[next]+" ") ||
			norm == prefixes[next] || strings.HasPrefix(norm, prefixes[next]+" ") {
			next++
		}
	}
	return next == len(prefixes)
}

// writtenFile returns the content a command handed to `tee`, which is how a
// file outside the install tree (the systemd unit) is written when the operator
// is not root. The second result reports whether such a command ran.
func (r *fakeRunner) writtenFile(target string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		if call.Path != "tee" || len(call.Args) == 0 || call.Args[0] != target {
			continue
		}
		reader, ok := call.Stdin.(*bytes.Reader)
		if !ok {
			return "", false
		}
		content := make([]byte, reader.Size())
		if _, err := reader.ReadAt(content, 0); err != nil && err != io.EOF {
			return "", false
		}
		return string(content), true
	}
	return "", false
}

// executed returns the commands that ran, for failure messages.
func (r *fakeRunner) executed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.calls))
	for _, call := range r.calls {
		out = append(out, call.String())
	}
	return out
}
