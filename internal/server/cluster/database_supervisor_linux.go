//go:build linux && dqlite

package cluster

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"gpuworks.ai/gpuworks/internal/logging"
)

const (
	// helperBinaryName is installed beside the server executable.
	helperBinaryName = "gpuworks-dqlite"
	// helperStartAttempts covers a restart right after the previous server
	// died: its child still holds the directory lock and the port until the
	// kernel delivers the parent-death signal.
	helperStartAttempts = 25
	helperStartPause    = 100 * time.Millisecond
	helperReadyWait     = 30 * time.Second
	helperStderrLimit   = 2048
	// roleRecordsEnv is set in the database process' environment by a server
	// that files role records. The process writes them only when it is set.
	roleRecordsEnv = "GPUWORKS_RAFT_RECORDS"
)

// helperDied runs when the child exits while a Database still depends on it.
// The pools cannot be repaired in place, so the server exits and its service
// manager restarts both processes. Tests replace it.
var helperDied = func(err error) {
	if record := helperExitRecord(err); record != nil {
		slog.Error("dqlite helper stopped", append(record, "err", err.Error())...)
	}
	// The records that lead up to this are still queued for the log file.
	logging.Flush()
	fmt.Fprintf(os.Stderr, "dqlite helper exited unexpectedly: %v\n", err)
	os.Exit(1)
}

// helperFilesystemUsage reads the size and free room of a filesystem with
// statfs, which writes nothing and so still answers on a full disk.
func helperFilesystemUsage(path string) (total, avail int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}

// helperIdentity is the single JSON line the child prints once it listens.
type helperIdentity struct {
	ID      uint64 `json:"id"`
	Address string `json:"address"`
	// Protocol is the contract version the child speaks.
	Protocol int `json:"protocol"`
}

type helperProcess struct {
	cmd *exec.Cmd
	// dir is the raft directory the child serves, "" for a command without
	// one.
	dir      string
	reap     chan struct{}
	reapOnce sync.Once
	exited   chan struct{}
	waitErr  error
	guarded  atomic.Bool
	stopping atomic.Bool
	// leadership is what the node's role records say about its leader.
	leadership *nodeLeadership
}

// helperCoreDumpsAllowed reports whether the operator explicitly opted out of
// disabling core dumps before starting the database process.
func helperCoreDumpsAllowed() bool {
	return os.Getenv(HelperAllowCoreEnv) == "1"
}

// disableHelperCoreDumps lowers only this process's soft RLIMIT_CORE to zero
// before spawning a database process, unless HelperAllowCoreEnv opts out. The
// child inherits Cur=0 atomically across fork/exec (preventing file core dumps
// from instruction 0) while the parent retains its hard limit so other tests
// in the same process are not permanently restricted. lockHelperCoreLimitHard
// then locks the child's hard limit to zero immediately after start.
func disableHelperCoreDumps() error {
	if helperCoreDumpsAllowed() {
		return nil
	}
	var cur unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &cur); err != nil {
		return fmt.Errorf("read RLIMIT_CORE for dqlite helper: %w", err)
	}
	if cur.Cur == 0 {
		return nil
	}
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{Cur: 0, Max: cur.Max}); err != nil {
		return fmt.Errorf("disable core dumps for dqlite helper: %w", err)
	}
	return nil
}

// lockHelperCoreLimitHard lowers the started child's hard RLIMIT_CORE to zero
// so the database process cannot raise its own soft limit back up. Called
// before the child can be waited on, so its PID cannot have been recycled;
// ESRCH means a short-lived helper already exited.
func lockHelperCoreLimitHard(pid int) error {
	if helperCoreDumpsAllowed() {
		return nil
	}
	err := unix.Prlimit(pid, unix.RLIMIT_CORE, &unix.Rlimit{Cur: 0, Max: 0}, nil)
	if err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("lock hard RLIMIT_CORE for dqlite helper pid %d: %w", pid, err)
	}
	return nil
}

// spawnHelper starts the child from a goroutine that stays locked to its OS
// thread until the child has exited. The kernel delivers the parent-death
// signal when the thread that forked the child exits, not when the process
// does, and the Go runtime ends a thread whose locked goroutine returns. A
// child started from an ordinary goroutine could therefore be killed under a
// healthy server. The caller must call release once it has finished reading
// the child's pipes.
func spawnHelper(cmd *exec.Cmd) (*helperProcess, error) {
	if err := disableHelperCoreDumps(); err != nil {
		return nil, err
	}
	p := &helperProcess{cmd: cmd, dir: argumentAfter(cmd.Args, "--dir"), reap: make(chan struct{}), exited: make(chan struct{})}
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		// Never unlocked: the thread ends with this goroutine, after the child.
		err := cmd.Start()
		if err == nil {
			if limitErr := lockHelperCoreLimitHard(cmd.Process.Pid); limitErr != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				err = limitErr
			}
		}
		started <- err
		if err != nil {
			return
		}
		<-p.reap
		p.waitErr = cmd.Wait()
		close(p.exited)
		if p.guarded.Load() && !p.stopping.Load() {
			helperDied(p.exitError())
		}
	}()
	if err := <-started; err != nil {
		return nil, fmt.Errorf("start dqlite helper: %w", err)
	}
	return p, nil
}

// exitError is how the child ended, with the code of an exit the server
// recognises.
func (p *helperProcess) exitError() error {
	return explainHelperExit(p.waitErr, p.dir, helperFilesystemUsage)
}

// release lets the owning thread collect the child. Wait closes the child's
// pipes, so it must not run before the caller has read them.
func (p *helperProcess) release() { p.reapOnce.Do(func() { close(p.reap) }) }

// discard kills a child that never became usable and collects it.
func (p *helperProcess) discard() {
	p.stopping.Store(true)
	_ = p.cmd.Process.Kill()
	p.release()
	<-p.exited
}

func helperBinary() (string, error) {
	if path := os.Getenv(HelperBinaryEnv); path != "" {
		return path, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(exe), helperBinaryName)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not installed beside the server executable (%s)", helperBinaryName, path)
	}
	return path, nil
}

func helperCommand(ctx context.Context, args ...string) (*exec.Cmd, error) {
	return helperCommandAs(ctx, nil, args...)
}

// helperCommandAs is helperCommand for a database process run as as. Such a
// process gets helperAccountEnvironment instead of this one's: an account
// can read its own processes' environments, and root's must not reach the
// service account that way. nil is helperCommand.
func helperCommandAs(ctx context.Context, as *HelperAccount, args ...string) (*exec.Cmd, error) {
	bin, err := helperBinary()
	if err != nil {
		return nil, err
	}
	var cmd *exec.Cmd
	if ctx == nil {
		cmd = exec.Command(bin, args...)
	} else {
		cmd = exec.CommandContext(ctx, bin, args...)
	}
	// The child must not outlive a server that was killed outright.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if as != nil {
		// The kernel applies the parent-death signal after the credentials
		// change, so the child still dies with this process.
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: as.UID, Gid: as.GID, Groups: []uint32{}}
		cmd.Env = helperAccountEnvironment()
	}
	return cmd, nil
}

// helperAccountEnvironment is the whole environment of a database process
// run as another account: a search path, a neutral home and locale, and the
// one variable the server process sets for it (startHelperAs).
func helperAccountEnvironment() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/", "LANG=C", roleRecordsEnv + "=1"}
}

func startHelperUntilReady(ctx context.Context, args []string) (*helperProcess, helperIdentity, error) {
	return startHelperUntilReadyAs(ctx, args, nil, processStorageStalls)
}

// startHelperUntilReadyAs starts the database process as the account as
// (nil for this process's) and files its health records into stalls (nil
// disables the storage stall window, as for single-member databases).
func startHelperUntilReadyAs(ctx context.Context, args []string, as *HelperAccount, stalls *storageStalls) (*helperProcess, helperIdentity, error) {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, helperIdentity{}, err
		}
		process, info, err := startHelperAs(ctx, args, as, stalls)
		if err == nil {
			return process, info, nil
		}
		if !helperStartRetryable(err) || attempt == helperStartAttempts {
			return nil, helperIdentity{}, err
		}
		timer := time.NewTimer(helperStartPause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, helperIdentity{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func helperLockBusy(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "lock is held by another process")
}

func helperStartRetryable(err error) bool {
	if helperLockBusy(err) {
		return true
	}
	text := err.Error()
	return strings.Contains(text, "address already in use")
}

// retryHelperLockBusy repeats an offline helper invocation while a dying
// previous database process still holds the directory lock until Pdeathsig
// terminates it.
func retryHelperLockBusy(ctx context.Context, fn func() error) error {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil || !helperLockBusy(err) || attempt == helperStartAttempts {
			return err
		}
		timer := time.NewTimer(helperStartPause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// startHelper starts the child and waits for its identity line. The child is
// not bound to ctx after that: only stop ends it.
func startHelper(ctx context.Context, args []string) (*helperProcess, helperIdentity, error) {
	return startHelperAs(ctx, args, nil, processStorageStalls)
}

func startHelperAs(ctx context.Context, args []string, as *HelperAccount, stalls *storageStalls) (*helperProcess, helperIdentity, error) {
	var info helperIdentity
	cmd, err := helperCommandAs(nil, as, args...)
	if err != nil {
		return nil, info, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, info, err
	}
	// Taken before the start, so that no record of it comes before the mark.
	leadership := newNodeLeadership(time.Now())
	var started time.Time
	if stalls != nil {
		started = stalls.noteProcessStart()
	}
	notes := &cappedStderr{stalls: stalls, noStalls: stalls == nil, started: started, leadership: leadership}
	cmd.Stderr = notes
	// Tells the database process that this server files its role records.
	// One that is not told keeps them to itself, so a server without this
	// code still finds a start error at the head of standard error. A
	// process run as another account already has it in its fixed
	// environment.
	if as == nil {
		cmd.Env = append(os.Environ(), roleRecordsEnv+"=1")
	}
	if helperCoreDumpsAllowed() {
		slog.Warn("dqlite helper core dumps are allowed by environment; remove after investigating crashes", "env", HelperAllowCoreEnv)
	}
	process, err := spawnHelper(cmd)
	if err != nil {
		return nil, info, err
	}
	process.leadership = leadership
	line := make(chan error, 1)
	go func() {
		raw, err := bufio.NewReader(stdout).ReadBytes('\n')
		if err == nil {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			err = decoder.Decode(&info)
		}
		line <- err
	}()
	timer := time.NewTimer(helperReadyWait)
	defer timer.Stop()
	var readErr error
	select {
	case <-ctx.Done():
		readErr = ctx.Err()
	case <-timer.C:
		readErr = errors.New("dqlite helper did not report its address in time")
	case err := <-line:
		if err != nil {
			readErr = fmt.Errorf("dqlite helper did not report its address: %w", err)
		} else if err := checkHelperProtocol(info.Protocol); err != nil {
			readErr = err
		} else if info.ID == 0 || info.Address == "" {
			readErr = errors.New("dqlite helper reported an incomplete identity")
		}
	}
	if readErr != nil {
		// Collecting the child closes the pipe, which releases the reader,
		// and completes stderr.
		process.discard()
		if text := strings.TrimSpace(notes.String()); text != "" {
			readErr = fmt.Errorf("%w: %s", readErr, text)
		}
		return nil, helperIdentity{}, readErr
	}
	process.release()
	return process, info, nil
}

// guard makes an exit of the child fatal. Before it, a failed open belongs to
// the caller, which may retry.
func (p *helperProcess) guard() {
	p.guarded.Store(true)
	select {
	case <-p.exited:
		if !p.stopping.Load() {
			helperDied(p.exitError())
		}
	default:
	}
}

// stop returns only after the child has exited, so the caller may read or
// move the raft directory. A child that ignores the interrupt for wait is
// killed and reported.
func (p *helperProcess) stop(wait time.Duration) error {
	p.stopping.Store(true)
	p.release()
	if wait > 0 {
		_ = p.cmd.Process.Signal(os.Interrupt)
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-p.exited:
			return nil
		case <-timer.C:
		}
	}
	_ = p.cmd.Process.Kill()
	<-p.exited
	if wait > 0 {
		return errors.New("dqlite helper ignored the interrupt and was killed")
	}
	return nil
}

// cappedStderr keeps the start of the child's diagnostics for a startup error
// and passes everything through to the server's own stderr, except the
// child's role records, which go to the server's log and, for health
// records, into the storage stall window stalls (nil for the window of this
// server process).
type cappedStderr struct {
	stalls   *storageStalls
	noStalls bool
	// started is when the database process writing here started.
	started time.Time
	mu      sync.Mutex
	b       bytes.Buffer
	once    sync.Once
	lines   *roleLineWriter
	// leadership receives the node's losses and findings of a leader; nil
	// keeps none.
	leadership *nodeLeadership
}

func (c *cappedStderr) Write(p []byte) (int, error) {
	c.once.Do(func() {
		tracker := newRoleTracker(nil)
		if !c.noStalls {
			tracker.stalls = stallsWindow(c.stalls)
		}
		tracker.started = c.started
		tracker.leadership = c.leadership
		c.lines = &roleLineWriter{tracker: tracker, rest: stderrNotes{c}}
	})
	return c.lines.Write(p)
}

// stderrNotes receives the lines that are not role records.
type stderrNotes struct{ c *cappedStderr }

func (n stderrNotes) Write(p []byte) (int, error) {
	n.c.mu.Lock()
	if remain := helperStderrLimit - n.c.b.Len(); remain > 0 {
		n.c.b.Write(p[:min(remain, len(p))])
	}
	n.c.mu.Unlock()
	_, _ = os.Stderr.Write(p)
	return len(p), nil
}

func (c *cappedStderr) String() string {
	if c.lines != nil {
		// A child that failed to start may have ended without a newline.
		c.lines.flush()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

// runHelper runs one of the child's offline commands to completion.
func runHelper(ctx context.Context, args ...string) ([]byte, error) {
	cmd, err := helperCommand(ctx, args...)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	process, err := spawnHelper(cmd)
	if err != nil {
		return nil, err
	}
	process.release()
	<-process.exited
	if process.waitErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if text := strings.TrimSpace(stderr.String()); text != "" {
			return nil, errors.New(text)
		}
		return nil, fmt.Errorf("dqlite helper %s: %w", args[0], process.waitErr)
	}
	return stdout.Bytes(), nil
}

// probeHelperVersion runs the helper's "version" subcommand and decodes its
// protocol version and advertised capabilities.
func probeHelperVersion(ctx context.Context) (HelperVersion, error) {
	out, err := runHelper(ctx, "version")
	if err != nil {
		return HelperVersion{}, err
	}
	return ParseHelperVersion(out)
}

// HelperExecutable is the database process's executable as this server would
// start it: what a diagnostics collection names the digest of.
func HelperExecutable() (string, error) { return helperBinary() }
