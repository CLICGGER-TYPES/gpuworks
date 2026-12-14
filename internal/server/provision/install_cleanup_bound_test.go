package provision

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedLog is a log sink the install's goroutines may write to while the
// test reads it.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Split(l.buf.String(), "\n")
}

// captureLogs sends the process log to the returned sink for one test.
func captureLogs(t *testing.T) *lockedLog {
	t.Helper()
	sink := &lockedLog{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(sink, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return sink
}

// requireGivenUpCleanupLogged fails unless exactly one warning names the
// clean-up command that was given up (and so the path left on the host)
// together with the reason it was given up. The line is the command log's
// (commandlog.Execution.Finish), which every remote command ends with.
func requireGivenUpCleanupLogged(t *testing.T, logs *lockedLog, command string) {
	t.Helper()
	var found []string
	for _, line := range logs.lines() {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, command) {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one warning naming the given-up clean-up %q, got %d: %q", command, len(found), found)
	}
	if !strings.Contains(found[0], "context deadline exceeded") {
		t.Fatalf("the warning does not say why the clean-up was given up: %s", found[0])
	}
}

// hangingRemove answers like handler, except that the install's clean-up
// command (rm of what it uploaded, recognised by match) does not come back
// until the test ends, the way rm does on a host whose mount has hung.
// reached is closed when that clean-up arrives.
func hangingRemove(t *testing.T, match func(string) bool, handler fakeSSHHandler) (fakeSSHHandler, <-chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	reached := make(chan struct{})
	var once sync.Once
	return func(cmd string, stdin io.Reader) (string, string, uint32) {
		if match(cmd) {
			once.Do(func() { close(reached) })
			<-release
			return "", "", 0
		}
		return handler(cmd, stdin)
	}, reached
}

// shortCleanupWait makes the clean-up bound short for one test.
func shortCleanupWait(t *testing.T, wait time.Duration) {
	t.Helper()
	before := remoteCleanupWait
	remoteCleanupWait = wait
	t.Cleanup(func() { remoteCleanupWait = before })
}

// awaitInstall waits for an install, failing if it outlives the bound.
func awaitInstall(t *testing.T, reached <-chan struct{}, bound time.Duration, install func() (SSHInstallReport, error)) (SSHInstallReport, error) {
	t.Helper()
	type result struct {
		report SSHInstallReport
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := install()
		done <- result{report, err}
	}()
	select {
	case <-reached:
	case res := <-done:
		t.Fatalf("the install returned before its clean-up ran: %v", res.err)
	case <-time.After(30 * time.Second):
		t.Fatal("the install never reached its clean-up")
	}
	gaveUp := time.Now()
	select {
	case res := <-done:
		if took := time.Since(gaveUp); took > bound {
			t.Fatalf("the install returned %s after its clean-up began; the bound is %s", took, bound)
		}
		return res.report, res.err
	case <-time.After(bound + 5*time.Second):
		t.Fatalf("the install did not return within %s of a clean-up that never comes back (GWKS-1037)", bound)
		return SSHInstallReport{}, errors.New("unreachable")
	}
}

// A Linux install whose host never finishes removing the uploaded
// install.sh gives the removal up after the clean-up bound and returns its
// own outcome: the agent was started, so the install succeeded.
//
//	go test ./internal/server/provision -count=1 -run '^TestAnInstallReturnsWhenItsCleanUpHangs'
func TestAnInstallReturnsWhenItsCleanUpHangsOnLinux(t *testing.T) {
	const wait = 300 * time.Millisecond
	shortCleanupWait(t, wait)
	logs := captureLogs(t)
	handler, reached := hangingRemove(t, func(cmd string) bool {
		return strings.HasPrefix(cmd, "rm -f ") && strings.Contains(cmd, ".gpuworks-install.")
	}, func(cmd string, stdin io.Reader) (string, string, uint32) {
		switch {
		case cmd == "id -u":
			return "0\n", "", 0
		case strings.HasPrefix(cmd, "uname -m"):
			return "x86_64\n", "", 0
		case strings.HasPrefix(cmd, "env GPUWORKS_AGENT_BINARY="):
			return "started via nohup pid 123\n", "", 0
		case strings.HasPrefix(cmd, "set +e"):
			return "systemd\n", "", 0
		case strings.HasPrefix(cmd, `sh -c 'cd "$HOME"`):
			return "/home/tester\n", "", 0
		case strings.HasPrefix(cmd, "mkdir -p"):
			_, _ = io.Copy(io.Discard, stdin)
			return "", "", 0
		default:
			return "", "", 0
		}
	})
	host, port := startFakeSSHServer(t, "tester", "pw", handler)
	installer := &SSHInstaller{Timeout: 5 * time.Second, ReadBin: func(string) ([]byte, error) { return []byte("agent-binary-contents"), nil }}
	_, err := awaitInstall(t, reached, wait+2*time.Second, func() (SSHInstallReport, error) {
		return installer.InstallSSH(t.Context(), SSHInstallRequest{
			Target: fmt.Sprintf("tester@%s:%d", host, port), ServerURL: "https://server.example", Token: "node-token",
			SSHAuth: SSHAuth{Password: "pw"},
		})
	})
	if err != nil {
		t.Fatalf("the install failed on its clean-up: %v", err)
	}
	requireGivenUpCleanupLogged(t, logs, "rm -f ")
}

// The same on a Mac, whose install removes its staging directory.
//
//	go test ./internal/server/provision -count=1 -run '^TestAnInstallReturnsWhenItsCleanUpHangs'
func TestAnInstallReturnsWhenItsCleanUpHangsOnAMac(t *testing.T) {
	const wait = 300 * time.Millisecond
	shortCleanupWait(t, wait)
	logs := captureLogs(t)
	mac := &fakeMac{arch: "arm64", sudoPassword: "pw", uploads: map[string][]byte{}}
	handler, reached := hangingRemove(t, func(cmd string) bool {
		return strings.HasPrefix(cmd, "rm -rf ") && strings.Contains(cmd, ".gpuworks-install")
	}, mac.handle)
	host, port := startFakeSSHServer(t, "me", "pw", handler)
	installer := NewSSHInstaller(func(name string) ([]byte, error) {
		if name != "gpuworks-agent-darwin-arm64" {
			return nil, errors.New("no artifact " + name)
		}
		return []byte("darwin agent binary"), nil
	})
	_, err := awaitInstall(t, reached, wait+2*time.Second, func() (SSHInstallReport, error) {
		return installer.InstallSSH(t.Context(), SSHInstallRequest{
			Target: "me@" + host, Port: port, SSHAuth: SSHAuth{Mode: AuthPassword, Password: "pw"}, ServerURL: "http://server:8800/", Token: "tok'en",
		})
	})
	if err != nil {
		t.Fatalf("the install failed on its clean-up: %v", err)
	}
	requireGivenUpCleanupLogged(t, logs, "rm -rf ")
}
