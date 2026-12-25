//go:build linux && dqlite

package cluster

import (
	"context"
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

	"golang.org/x/sys/unix"
)

const (
	helperCoreSubprocessEnv           = "GPUWORKS_TEST_HELPER_CORE_SUBPROCESS"
	helperCoreSubprocessDir           = "GPUWORKS_TEST_HELPER_CORE_DIR"
	helperCoreSubprocessExpectNonZero = "GPUWORKS_TEST_HELPER_CORE_EXPECT_NONZERO"
)

// parseProcCoreLimit extracts the soft and hard values from the
// "Max core file size" row of /proc/<pid>/limits.
func parseProcCoreLimit(pid int) (soft, hard string, err error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/limits")
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		rest, ok := strings.CutPrefix(line, "Max core file size")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 2 {
			return "", "", fmt.Errorf("unexpected Max core file size row: %q", line)
		}
		return fields[0], fields[1], nil
	}
	return "", "", errors.New("Max core file size row not found in /proc limits")
}

// raiseSoftCoreLimit raises this subprocess's soft RLIMIT_CORE to a non-zero
// value when the kernel's hard limit permits it, so the tests prove that
// spawnHelper actually lowers a non-zero core limit rather than merely
// inheriting a zero default from the host shell.
func raiseSoftCoreLimit() (unix.Rlimit, bool, error) {
	var cur unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &cur); err != nil {
		return cur, false, err
	}
	if cur.Max == 0 {
		return cur, false, nil
	}
	const want uint64 = 16 << 20
	target := want
	if cur.Max != unix.RLIM_INFINITY && cur.Max < target {
		target = cur.Max
	}
	if target == 0 {
		return cur, false, nil
	}
	next := unix.Rlimit{Cur: target, Max: cur.Max}
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &next); err != nil {
		return cur, false, err
	}
	return next, true, nil
}

func corePatternIsPipe() bool {
	raw, err := os.ReadFile("/proc/sys/kernel/core_pattern")
	if err != nil {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(string(raw)), "|")
}

func assertNoCoreFiles(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "core") {
				t.Fatalf("unexpected core file %s in %s", entry.Name(), dir)
			}
		}
	}
}

// TestHelperCoreDumpSubprocess is re-executed in an isolated process so
// permanently lowering RLIMIT_CORE.Max to 0 does not affect other tests in
// the package. When invoked outside the parent test it returns immediately
// without skipping (make test-ha-guards fails on any skipped guard).
func TestHelperCoreDumpSubprocess(t *testing.T) {
	mode := os.Getenv(helperCoreSubprocessEnv)
	if mode == "" {
		return
	}
	workDir := os.Getenv(helperCoreSubprocessDir)
	if workDir == "" {
		t.Fatal("missing working directory for core-dump subprocess")
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	raised, hadNonZero, err := raiseSoftCoreLimit()
	if err != nil {
		t.Fatalf("raise soft RLIMIT_CORE: %v", err)
	}
	if os.Getenv(helperCoreSubprocessExpectNonZero) == "1" && !hadNonZero {
		t.Fatalf("parent process had non-zero RLIMIT_CORE.Max, but subprocess saw Max=%d (a prior test poisoned RLIMIT_CORE.Max)", raised.Max)
	}
	switch mode {
	case "default-fake":
		runCoreDumpDefaultFakeSubprocess(t, workDir, raised.Max)
	case "allow-env":
		runCoreDumpAllowEnvSubprocess(t, raised, hadNonZero)
	case "default-real":
		runCoreDumpDefaultRealSubprocess(t, workDir, raised.Max)
	default:
		t.Fatalf("unknown subprocess mode %q", mode)
	}
}

func runCoreDumpDefaultFakeSubprocess(t *testing.T, workDir string, initialParentMax uint64) {
	t.Helper()
	// After startHelperUntilReady returns, lockHelperCoreLimitHard has locked
	// the child's hard limit to 0; touching "$0.check" lets the child test
	// raising its hard limit deterministically with zero startup race.
	fakeHelper(t, `case "$1" in
version)
  awk '/^Max core file size/ {print $5}' /proc/$$/limits > "$0.version_soft"
  echo '{"protocol":1}'
  exit 0
  ;;
esac
`+fakeReady+`
while [ ! -f "$0.check" ]; do sleep 0.01; done
if ulimit -Hc 1024 2>/dev/null; then
  echo raised > "$0.raised"
else
  echo refused > "$0.raised"
fi
exec sleep 60`)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	process, _, err := startHelperUntilReady(ctx, []string{"--dir", workDir, "--address", "127.0.0.1:9001"})
	if err != nil {
		t.Fatal(err)
	}
	// Parent's hard RLIMIT_CORE must remain intact so later tests are unaffected.
	var parentAfter unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &parentAfter); err != nil {
		_ = process.stop(0)
		t.Fatalf("parent Getrlimit after spawn: %v", err)
	}
	if parentAfter.Cur != 0 || parentAfter.Max != initialParentMax {
		_ = process.stop(0)
		t.Fatalf("parent RLIMIT_CORE after spawn = {Cur:%d Max:%d}, want {Cur:0 Max:%d}", parentAfter.Cur, parentAfter.Max, initialParentMax)
	}
	soft, hard, err := parseProcCoreLimit(process.cmd.Process.Pid)
	if err != nil {
		_ = process.stop(0)
		t.Fatal(err)
	}
	if soft != "0" || hard != "0" {
		_ = process.stop(0)
		t.Fatalf("helper /proc/%d/limits Max core file size = soft:%s hard:%s, want 0/0", process.cmd.Process.Pid, soft, hard)
	}
	if err := os.WriteFile(os.Getenv(HelperBinaryEnv)+".check", []byte("1"), 0o600); err != nil {
		_ = process.stop(0)
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var raisedState []byte
	for time.Now().Before(deadline) {
		raisedState, err = os.ReadFile(os.Getenv(HelperBinaryEnv) + ".raised")
		if err == nil && strings.TrimSpace(string(raisedState)) != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || strings.TrimSpace(string(raisedState)) != "refused" {
		_ = process.stop(0)
		t.Fatalf("child attempted to raise hard RLIMIT_CORE: state=%q err=%v", raisedState, err)
	}
	// Crash the child with SIGABRT and verify no core file is written.
	process.stopping.Store(true)
	if err := process.cmd.Process.Signal(syscall.SIGABRT); err != nil {
		t.Fatal(err)
	}
	<-process.exited
	var exitErr *exec.ExitError
	if !errors.As(process.waitErr, &exitErr) {
		t.Fatalf("expected ExitError after SIGABRT, got %v", process.waitErr)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || ws.Signal() != syscall.SIGABRT {
		t.Fatalf("wait status = %v, want SIGABRT", exitErr.Sys())
	}
	if !corePatternIsPipe() && ws.CoreDump() {
		t.Fatal("crashed helper reported CoreDump=true under file core_pattern")
	}
	assertNoCoreFiles(t, workDir)

	// Offline helper invocations go through spawnHelper and inherit Cur=0 from instruction 0.
	if _, err := probeHelperVersion(ctx); err != nil {
		t.Fatalf("probeHelperVersion: %v", err)
	}
	verSoft, err := os.ReadFile(os.Getenv(HelperBinaryEnv) + ".version_soft")
	if err != nil || strings.TrimSpace(string(verSoft)) != "0" {
		t.Fatalf("offline helper soft Max core file size = %q err=%v, want \"0\"", verSoft, err)
	}
}

func runCoreDumpAllowEnvSubprocess(t *testing.T, raised unix.Rlimit, hadNonZero bool) {
	t.Helper()
	t.Setenv(HelperAllowCoreEnv, "1")
	fakeHelper(t, fakeReady+`exec sleep 60`)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	process, _, err := startHelperUntilReady(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = process.stop(0) }()
	soft, hard, err := parseProcCoreLimit(process.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if hadNonZero {
		wantSoft := strconv.FormatUint(raised.Cur, 10)
		if soft != wantSoft {
			t.Fatalf("with %s=1, helper soft core limit = %s, want %s", HelperAllowCoreEnv, soft, wantSoft)
		}
		if raised.Max == unix.RLIM_INFINITY && hard != "unlimited" {
			t.Fatalf("with %s=1, helper hard core limit = %s, want unlimited", HelperAllowCoreEnv, hard)
		}
	}
}

func runCoreDumpDefaultRealSubprocess(t *testing.T, workDir string, initialParentMax uint64) {
	t.Helper()
	// Force Go's runtime in gpuworks-dqlite to abort into the kernel rather than
	// exiting with status 2 so SIGABRT actually exercises the kernel's core-dump
	// path under RLIMIT_CORE=0.
	t.Setenv("GOTRACEBACK", "crash")
	raftDir := filepath.Join(workDir, "raft")
	if err := os.MkdirAll(raftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	addr := databaseTLSConfig(t, nil, nil).Address
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	process, _, err := startHelperUntilReady(ctx, []string{"--dir", raftDir, "--address", addr})
	if err != nil {
		t.Fatal(err)
	}
	var parentAfter unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &parentAfter); err != nil {
		_ = process.stop(0)
		t.Fatalf("parent Getrlimit after real helper spawn: %v", err)
	}
	if parentAfter.Cur != 0 || parentAfter.Max != initialParentMax {
		_ = process.stop(0)
		t.Fatalf("parent RLIMIT_CORE after real helper spawn = {Cur:%d Max:%d}, want {Cur:0 Max:%d}", parentAfter.Cur, parentAfter.Max, initialParentMax)
	}
	soft, hard, err := parseProcCoreLimit(process.cmd.Process.Pid)
	if err != nil {
		_ = process.stop(0)
		t.Fatal(err)
	}
	if soft != "0" || hard != "0" {
		_ = process.stop(0)
		t.Fatalf("real helper /proc/%d/limits Max core file size = soft:%s hard:%s, want 0/0", process.cmd.Process.Pid, soft, hard)
	}
	// Crash the real helper with SIGABRT and verify no core file lands in
	// either the working directory or the raft directory.
	process.stopping.Store(true)
	if err := process.cmd.Process.Signal(syscall.SIGABRT); err != nil {
		t.Fatal(err)
	}
	<-process.exited
	var exitErr *exec.ExitError
	if !errors.As(process.waitErr, &exitErr) {
		t.Fatalf("expected ExitError after SIGABRT on real helper, got %v", process.waitErr)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || (ws.Signal() != syscall.SIGABRT && ws.Signal() != syscall.SIGQUIT) {
		t.Fatalf("real helper wait status = %v (signal %v), want SIGABRT or SIGQUIT", exitErr.Sys(), ws.Signal())
	}
	if !corePatternIsPipe() && ws.CoreDump() {
		t.Fatal("crashed real helper reported CoreDump=true under file core_pattern")
	}
	assertNoCoreFiles(t, workDir, raftDir)
}

func runCoreDumpSubprocess(t *testing.T, mode string) {
	t.Helper()
	var parentLim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &parentLim); err != nil {
		t.Fatalf("parent Getrlimit(RLIMIT_CORE): %v", err)
	}
	expectNonZero := "0"
	if parentLim.Max > 0 {
		expectNonZero = "1"
	}
	workDir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperCoreDumpSubprocess$", "-test.v")
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, HelperAllowCoreEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		helperCoreSubprocessEnv+"="+mode,
		helperCoreSubprocessDir+"="+workDir,
		helperCoreSubprocessExpectNonZero+"="+expectNonZero,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("core-dump subprocess (%s) failed: %v\n%s", mode, err, out)
	}
}

func TestHelperCoreDumpsDisabledByDefaultAndAllowedByEnv(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		runCoreDumpSubprocess(t, "default-fake")
	})
	t.Run("allowed by env", func(t *testing.T) {
		runCoreDumpSubprocess(t, "allow-env")
	})
}

func TestRealDatabaseHelperStartsWithZeroCoreLimit(t *testing.T) {
	requireDatabaseHelper(t)
	runCoreDumpSubprocess(t, "default-real")
}
