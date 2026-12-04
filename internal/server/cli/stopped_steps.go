package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/selfinstall"
)

// stoppedStepsUsage is what `service-stopped-steps` prints for a usage it
// does not know. The subcommand is hidden: an upgrade asks a staged release
// through it, people do not.
const stoppedStepsUsage = `usage:
  gpuworks service-stopped-steps version
  gpuworks service-stopped-steps check --dir DIR
  gpuworks service-stopped-steps apply --dir DIR --user NAME --uid UID --gid GID`

// stoppedStepsCommand answers `service-stopped-steps` for a build that
// registers stopped-service steps (docs/adr/0093 amendment R2): one line of
// JSON on stdout, printed last (selfinstall.StepsAnswer). Exit status 0 is
// an answer, 1 a refusal and 2 a usage it does not know; the upgrade asking
// takes an answer only with 0 and a refusal only with 1, so a crash (a Go
// panic also exits 2) is never read as either. Everything else it, and the
// commands its steps run, print goes to stderr, which the upgrade asking
// sends to the steps' log. SIGTERM (to its process group) cancels its
// context: the steps stop at their next checkpoint and it refuses.
func (o Options) stoppedStepsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, stoppedStepsUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	fs := flag.NewFlagSet(selfinstall.ServiceStoppedStepsCommand+" "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "install directory")
	user := fs.String("user", "", "the account the service runs as")
	uid := fs.String("uid", "", "its uid")
	gid := fs.String("gid", "", "the service's gid")
	if fs.Parse(rest) != nil || fs.NArg() > 0 {
		fmt.Fprintln(stderr, stoppedStepsUsage)
		return 2
	}
	inst := func() *selfinstall.Installer {
		deps := o.installDeps(stderr)
		// The steps' commands stay in this process's group, which is the
		// one of its own the upgrade started it in: the group an operator
		// sends SIGTERM to (docs/adr/0093 amendment R2).
		deps.Run = selfinstall.ExecRunner{Stderr: stderr, KeepProcessGroup: true}
		streams := &selfinstall.IO{In: strings.NewReader(""), Out: stderr, Err: stderr, IsTerminal: func() bool { return false }}
		return selfinstall.New(selfinstall.NewLayout(*dir, "", ""), deps, streams).WithServiceStoppedSteps(o.ServiceStoppedSteps...)
	}
	switch {
	case verb == "version" && len(rest) == 0:
		return o.answerSteps(stdout, selfinstall.StepsAnswer{Protocol: json.RawMessage(strconv.Itoa(selfinstall.ServiceStoppedStepsProtocol))}, nil)
	case verb == "check" && *dir != "" && *user == "" && *uid == "" && *gid == "":
		pending, err := inst().CheckServiceStoppedSteps(ctx)
		return o.answerSteps(stdout, selfinstall.StepsAnswer{Pending: &pending}, err)
	case verb == "apply" && *dir != "" && *user != "":
		account, ok := parseAccount(*user, *uid, *gid)
		if !ok {
			break
		}
		err := inst().ApplyServiceStoppedSteps(ctx, account)
		return o.answerSteps(stdout, selfinstall.StepsAnswer{Done: true}, err)
	}
	fmt.Fprintln(stderr, stoppedStepsUsage)
	return 2
}

// parseAccount reads --user, --uid and --gid.
func parseAccount(name, uid, gid string) (selfinstall.ServiceAccount, bool) {
	u, uidErr := strconv.ParseUint(uid, 10, 32)
	g, gidErr := strconv.ParseUint(gid, 10, 32)
	if uidErr != nil || gidErr != nil {
		return selfinstall.ServiceAccount{}, false
	}
	return selfinstall.ServiceAccount{Name: name, UID: uint32(u), GID: uint32(g)}, true
}

// answerSteps prints answer, or err as a refusal with the build's product
// code, and returns the exit status.
func (o Options) answerSteps(stdout io.Writer, answer selfinstall.StepsAnswer, err error) int {
	status := 0
	if err != nil {
		mapped := o.coded(err)
		code, params := failureCode(mapped)
		answer = selfinstall.StepsAnswer{Code: code, Params: params, Message: mapped.Error()}
		status = 1
	}
	line, marshalErr := json.Marshal(answer)
	if marshalErr != nil {
		// Params a build gave that JSON cannot hold: the refusal still goes
		// out, with its code and text.
		answer.Params = nil
		line, _ = json.Marshal(answer)
	}
	fmt.Fprintln(stdout, string(line))
	return status
}

// coded is err with the build's product code (Options.ErrorCodes); err as it
// is without a mapping or for an error the mapping does not know.
func (o Options) coded(err error) error {
	if err == nil || o.ErrorCodes == nil {
		return err
	}
	if mapped := o.ErrorCodes(err); mapped != nil {
		return mapped
	}
	return err
}

// failed is the log attributes of the error a command ends with. Without a
// mapping they are the error alone, as they always were; with one, the
// error carries the build's code, and the line carries the code and its
// parameters as failureAttrs adds them.
func (o Options) failed(err error) []any {
	if o.ErrorCodes == nil {
		return []any{"err", err}
	}
	return failureAttrs(o.coded(err))
}

// logFailure logs a command's failure as Run logs a built-in one.
func (o Options) logFailure(log *slog.Logger, msg string, err error) {
	log.Error(msg, o.failed(err)...)
}
