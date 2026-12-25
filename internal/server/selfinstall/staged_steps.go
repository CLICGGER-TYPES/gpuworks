package selfinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A build that registers stopped-service steps answers, for the release it
// is, which steps that release runs (docs/adr/0093, amendment R2). upgrade
// asks the release it stages, not itself: the steps belong to the release
// being installed. A build without steps does not know the subcommand and
// answers like any other unknown one, so the question costs the community
// build nothing.
const (
	// ServiceStoppedStepsCommand is the hidden subcommand: `version`,
	// `check --dir DIR` and `apply --dir DIR --user NAME --uid N --gid N`.
	ServiceStoppedStepsCommand = "service-stopped-steps"
	// ServiceStoppedStepsProtocol is the version of the one line of JSON the
	// subcommand prints. A change to that line raises it; an upgrade refuses
	// a release that answers a protocol it does not know.
	ServiceStoppedStepsProtocol = 1
)

// helperName is the database helper a release archive may carry beside the
// binary. An upgrade with steps takes it out with the binary, so the steps of
// the staged release find it next to the binary that runs them.
const helperName = "gpuworks-dqlite"

// StepsAnswer is the one line of JSON `service-stopped-steps` prints on
// stdout, last, once its work is done:
//
//   - `version`: {"protocol":1};
//   - `check`: {"pending":true} or {"pending":false};
//   - `apply`: {"done":true};
//   - a refusal of check or apply: {"code":"…","params":{…},"message":"…"},
//     exit status 1. Code and Params are the build's product code for the
//     error (cli.Options.ErrorCodes), empty when it has none.
type StepsAnswer struct {
	Protocol json.RawMessage `json:"protocol,omitempty"`
	Pending  *bool           `json:"pending,omitempty"`
	Done     bool            `json:"done,omitempty"`
	Code     string          `json:"code,omitempty"`
	Params   map[string]any  `json:"params,omitempty"`
	Message  string          `json:"message,omitempty"`
}

// refusal reports whether the answer is a refusal.
func (a StepsAnswer) refusal() bool { return a.Code != "" || a.Message != "" }

// err is the refusal as an error: the step's code wrapped as a product
// error, so the build's code reaches the operator unchanged.
func (a StepsAnswer) err() error {
	if a.Code == "" {
		return errors.New(a.Message)
	}
	return messages.WrapProductError(a.Code, a.Message, a.Params, nil)
}

// lastAnswer reads the last line of out as an answer.
func lastAnswer(out string) (StepsAnswer, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	if !strings.HasPrefix(line, "{") {
		return StepsAnswer{}, false
	}
	var answer StepsAnswer
	if err := json.Unmarshal([]byte(line), &answer); err != nil {
		return StepsAnswer{}, false
	}
	return answer, true
}

// StagedStepsError is a release that answered the steps protocol but whose
// answer cannot be used: a protocol this build does not know, or a check or
// apply that crashed or printed no complete answer. Before the data was
// changed nothing was; the release's own install is the way to install it.
type StagedStepsError struct {
	Release string
	Detail  string
}

func (e *StagedStepsError) Error() string {
	return fmt.Sprintf("release %s runs steps with the service stopped, but %s; install it with the `gpuworks install --dir` of its own archive", e.Release, e.Detail)
}

// UpgradeHeldError is an upgrade that failed after the staged release's
// steps began changing the data. It is not rolled back: the snapshot holds
// the database as it was before the steps, and putting it back beside what
// they wrote would refuse the next conversion and lose what was written
// since. Err is the cause, the step's code wrapped inside.
type UpgradeHeldError struct {
	Release string
	Backup  string
	Err     error
}

func (e *UpgradeHeldError) Error() string {
	return fmt.Sprintf("upgrade to %s failed after its steps with the service stopped began, and was not rolled back: %v. The snapshot taken before them is %s; fix the cause, then run the `gpuworks install --dir` of the %s archive",
		e.Release, e.Err, e.Backup, e.Release)
}

func (e *UpgradeHeldError) Unwrap() error { return e.Err }

// ReplicaTargetError is an upgrade over the replicated database to a release
// whose upgrade snapshot does not hold it (console upgrade protocol below
// Required): a rollback could not put the database back, and a release from
// before the replicated database was refused at startup starts on a new,
// empty one. Nothing was changed.
type ReplicaTargetError struct {
	Release  string
	Protocol int
	Required int
}

func (e *ReplicaTargetError) Error() string {
	return fmt.Sprintf("release %s speaks console upgrade protocol %d, below %d: its upgrade snapshot does not hold the replicated database, so a rollback could not keep it, and an older release would start on an empty database instead; to go back to a release from before the conversion, stop the service and restore the snapshot in backups/ taken before it",
		e.Release, e.Protocol, e.Required)
}

// Bounds on what a staged release may do when it is asked about its steps:
// its answer is one short line, and a binary that hangs or floods its output
// must not hang or exhaust the upgrade. `check` reads the database and the
// data directory; `apply` (the conversion) has no bound.
const (
	stepsVersionTimeout = 10 * time.Second
	stepsCheckTimeout   = 10 * time.Minute
	stepsOutputLimit    = 1 << 20
)

// exitStatus is the exit status err carries, -1 for none (a command that
// did not start, or was killed by a signal).
func exitStatus(err error) int {
	var exited interface{ ExitCode() int }
	if errors.As(err, &exited) {
		return exited.ExitCode()
	}
	return -1
}

// tailBuffer keeps the last limit bytes written to it: the answer is the
// last line, and whatever a broken binary printed before it is dropped.
type tailBuffer struct {
	buf   []byte
	limit int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.limit {
		t.buf = append(t.buf[:0], p[len(p)-t.limit:]...)
		return n, nil
	}
	if over := len(t.buf) + len(p) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// stepsSelf is this process's own account: the step commands run as it,
// with the fixed environment of a command run as an account (Command.As),
// so the caller's GPUWORKS_DQLITE_BIN or secrets reach neither `check` nor
// `apply`, and in a process group of their own.
func (i *Installer) stepsSelf() ServiceAccount {
	euid := i.deps.Euid()
	name := "root"
	if euid != 0 {
		name = strconv.Itoa(euid)
		if u, err := user.LookupId(name); err == nil {
			name = u.Username
		}
	}
	return ServiceAccount{Name: name, UID: uint32(euid), GID: uint32(i.egid())}
}

// stepCommand runs a `service-stopped-steps` command of binary as this
// process's account and returns the end of what it printed on stdout,
// whether or not it failed. Its stderr goes to stderr; timeout 0 is none.
func (i *Installer) stepCommand(ctx context.Context, cmd Command, stderr io.Writer, timeout time.Duration) (string, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	self := i.stepsSelf()
	out := &tailBuffer{limit: stepsOutputLimit}
	cmd.As, cmd.Dir = &self, i.layout.DataDir
	cmd.Stdout, cmd.Stderr = out, stderr
	err := i.deps.Run.Run(ctx, cmd)
	return string(out.buf), err
}

// probeStagedSteps asks the staged binary which steps protocol it speaks.
// A release that does not answer with a line of JSON and exit status 0 (a
// community build, an enterprise build from before the protocol, a
// `version` that failed or timed out) has no steps: answered is false, as
// it was for every release before.
func (i *Installer) probeStagedSteps(ctx context.Context, staged, release string) (answered bool, err error) {
	if err := i.verifyStagedBeforeExec(staged); err != nil {
		return false, fmt.Errorf("refusing to probe staged binary steps: %w", err)
	}
	out, runErr := i.stepCommand(ctx, Command{Path: staged, Args: []string{ServiceStoppedStepsCommand, "version"}}, io.Discard, stepsVersionTimeout)
	if runErr != nil {
		return false, nil //nolint:nilerr // A release that cannot answer has no steps, as before the protocol.
	}
	answer, ok := lastAnswer(out)
	if !ok {
		return false, nil
	}
	var protocol int
	if len(answer.Protocol) == 0 || json.Unmarshal(answer.Protocol, &protocol) != nil {
		return true, &StagedStepsError{Release: release, Detail: fmt.Sprintf("its protocol %s is not a number", strings.TrimSpace(out))}
	}
	if protocol != ServiceStoppedStepsProtocol {
		return true, &StagedStepsError{Release: release, Detail: fmt.Sprintf("it speaks steps protocol %d and this binary speaks %d", protocol, ServiceStoppedStepsProtocol)}
	}
	return true, nil
}

// readAnswer is the answer of a check or apply: a refusal only with exit
// status 1, an answer only with exit status 0. Any other ending (a crash, a
// Go panic's exit status 2, a timeout, a signal, a usage the binary does
// not know) is no answer, whatever it printed.
func readAnswer(out string, err error) (StepsAnswer, bool) {
	answer, ok := lastAnswer(out)
	switch {
	case !ok:
		return StepsAnswer{}, false
	case answer.refusal():
		return answer, err != nil && exitStatus(err) == 1
	}
	return answer, err == nil
}

// checkStagedSteps runs binary's `check` on this installation and returns
// whether its steps have work. A refusal is the step's code; anything that
// is not a complete answer is a StagedStepsError.
func (i *Installer) checkStagedSteps(ctx context.Context, binary, release string, account ServiceAccount) (bool, error) {
	if err := i.verifyStagedBeforeExec(binary); err != nil {
		return false, fmt.Errorf("refusing to run staged binary check: %w", err)
	}
	out, err := i.stepCommand(ctx, Command{Path: binary, Args: []string{ServiceStoppedStepsCommand, "check", "--dir", i.layout.Dir}}, i.stepLog(account), stepsCheckTimeout)
	answer, ok := readAnswer(out, err)
	switch {
	case ok && answer.refusal():
		return false, answer.err()
	case ok && answer.Pending != nil:
		return *answer.Pending, nil
	}
	return false, &StagedStepsError{Release: release, Detail: "its check gave no answer (" + unanswered(err, out) + ")"}
}

// applyStagedSteps runs the installed binary's `apply`, as this process's
// account, in a process group of its own (Command.As); the steps inside it
// drop to account, and the commands they start stay in apply's group
// (ExecRunner.KeepProcessGroup). The terminal's SIGINT and SIGHUP reach none
// of them. This process ignores SIGINT, SIGTERM and SIGHUP until apply
// returns (holdSignals), and apply runs on a context they do not cancel, so
// a conversion that may run for long is not cut off by a Ctrl-C, a second
// one, or a closed terminal. To stop it, send SIGTERM to apply's process
// group (`kill -TERM -<pid of apply>`): apply stops its steps and refuses,
// and the upgrade is held.
func (i *Installer) applyStagedSteps(ctx context.Context, release string, account ServiceAccount) error {
	cmd := Command{
		Path: i.layout.Binary(),
		Args: []string{ServiceStoppedStepsCommand, "apply", "--dir", i.layout.Dir,
			"--user", account.Name, "--uid", strconv.FormatUint(uint64(account.UID), 10), "--gid", strconv.FormatUint(uint64(account.GID), 10)},
	}
	resume := i.holdSignals()
	out, err := i.stepCommand(context.WithoutCancel(ctx), cmd, i.stepLog(account), 0)
	resume()
	answer, ok := readAnswer(out, err)
	switch {
	case ok && answer.refusal():
		return answer.err()
	case ok && answer.Done:
		return nil
	}
	return &StagedStepsError{Release: release, Detail: "its apply gave no answer (" + unanswered(err, out) + ")"}
}

// unanswered describes a step command that gave no answer.
func unanswered(err error, out string) string {
	out = strings.TrimSpace(out)
	switch {
	case err != nil && out == "":
		return err.Error()
	case err != nil:
		return fmt.Sprintf("%v; it printed %q", err, out)
	case out == "":
		return "it printed nothing"
	}
	return fmt.Sprintf("it printed %q", out)
}

// holdSignals makes this process ignore SIGINT, SIGTERM and SIGHUP until
// the returned function is called.
func (i *Installer) holdSignals() func() {
	if i.deps.HoldSignals != nil {
		return i.deps.HoldSignals()
	}
	return holdSignals()
}

func (i *Installer) egid() int {
	if i.deps.Egid != nil {
		return i.deps.Egid()
	}
	return os.Getegid()
}

// stepLog is where the step commands' stderr goes: one file per run,
// logs/service-stopped-steps-<time>.log, apart from the service's log. Root
// creates it owned by the service account, so no file of root's is left in
// logs/. When it cannot be created the output is discarded, with a warning.
func (i *Installer) stepLog(account ServiceAccount) io.Writer {
	if i.stepLogFile != nil {
		return i.stepLogFile
	}
	if err := mkdirAll(i.layout.LogsDir, dirMode); err != nil {
		i.io.Warn("warning: could not create %s for the steps' log: %v", i.layout.LogsDir, err)
		return io.Discard
	}
	path := filepath.Join(i.layout.LogsDir, "service-stopped-steps-"+i.deps.now().UTC().Format("20060102T150405Z")+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		i.io.Warn("warning: could not create the steps' log %s: %v", path, err)
		return io.Discard
	}
	if i.deps.Euid() == 0 && account.Name != "" && account.Name != "root" {
		if err := f.Chown(int(account.UID), int(account.GID)); err != nil {
			i.io.Warn("warning: could not give the steps' log %s to %s: %v", path, account.Name, err)
		}
	}
	i.stepLogFile = f
	i.io.Say("the steps' output goes to %s", path)
	return f
}

// closeStepLog closes the steps' log, if this run opened one.
func (i *Installer) closeStepLog() {
	if i.stepLogFile != nil {
		_ = i.stepLogFile.Close()
		i.stepLogFile = nil
	}
}

// CheckServiceStoppedSteps runs every step's Check on the installation in
// the layout's directory, with the data and log directories its server.yaml
// names, and reports whether any has work. It is `service-stopped-steps
// check`; the error is the step's own, for the build to give its code.
func (i *Installer) CheckServiceStoppedSteps(ctx context.Context) (bool, error) {
	if err := i.adoptInstalled(ctx); err != nil {
		return false, err
	}
	pending := false
	for _, step := range i.stoppedSteps {
		work, err := step.Check(ctx, i.deps.Run, i.layout)
		if err != nil {
			return false, err
		}
		pending = pending || work
	}
	return pending, nil
}

// ApplyServiceStoppedSteps runs every step's Apply on the installation in
// the layout's directory for the service account. It is
// `service-stopped-steps apply`.
func (i *Installer) ApplyServiceStoppedSteps(ctx context.Context, account ServiceAccount) error {
	if err := i.adoptInstalled(ctx); err != nil {
		return err
	}
	for _, step := range i.stoppedSteps {
		if err := step.Apply(ctx, i.deps.Run, i.layout, account); err != nil {
			return err
		}
	}
	return nil
}

// adoptInstalled points the layout at the installation's server.yaml, as an
// upgrade reads it.
func (i *Installer) adoptInstalled(ctx context.Context) error {
	inst, err := i.readInstallation(ctx)
	if err != nil {
		return err
	}
	i.adoptLayout(inst.Config, false, false)
	return nil
}
