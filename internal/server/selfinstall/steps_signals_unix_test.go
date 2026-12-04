//go:build unix

package selfinstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What an operator's signals do while stopped-service steps change the data
// (docs/adr/0093 amendment R2): install and upgrade ignore SIGINT, SIGTERM
// and SIGHUP until the steps return, however many arrive, and the service
// start and probe that follow run on a context those signals do not
// cancel. The run happens in a child of this test binary, with the
// production signal handling and the command line's context (cancelled on
// the first SIGINT or SIGTERM, after which those signals kill again), so a
// signal that is not held ends the child and fails the test.

const signalChildEnv = "GPUWORKS_SELFINSTALL_SIGNAL_CHILD"

// commandContext is cli's cmdContext, which this leaf package cannot
// import: cancelled on SIGINT and SIGTERM, then their default again.
func commandContext() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	return ctx
}

// signalsDuringSteps are what each case sends this process while the steps
// run: a Ctrl-C, or a Ctrl-C followed by more of everything.
var signalsDuringSteps = map[string][]syscall.Signal{
	"one Ctrl-C":   {syscall.SIGINT},
	"many signals": {syscall.SIGINT, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGTERM},
}

// sendSignals sends this process sigs while a step runs, and gives them time
// to arrive before the step returns.
func sendSignals(t *testing.T, sigs []syscall.Signal) {
	for _, sig := range sigs {
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Error(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
}

// TestStepsSurviveSignalsChild is the child: it runs one upgrade or install
// with steps under commandContext and the production signal handling, and
// sends itself the case's signals while the steps run. It does nothing
// unless the parent starts it.
func TestStepsSurviveSignalsChild(t *testing.T) {
	spec := os.Getenv(signalChildEnv)
	if spec == "" {
		return
	}
	command, name, _ := strings.Cut(spec, "/")
	sigs := signalsDuringSteps[name]
	ctx := commandContext()
	switch command {
	case "upgrade":
		h, archive, _ := stepsUpgrade(t)
		h.stagedSteps(protocolOne, pendingAnswer(t, true))
		h.installedApplies(answer(t, StepsAnswer{Done: true}))
		h.run.on = func(cmd Command) {
			if cmd.String() == h.applyCommand() {
				sendSignals(t, sigs)
			}
		}
		if _, err := h.installer.Upgrade(ctx, archiveReq(archive)); err != nil {
			t.Fatalf("upgrade after %v during apply: %v", sigs, err)
		}
		if !h.run.ranInOrder(h.applyCommand(), "sudo systemctl restart gpuworks") {
			t.Fatalf("the service was not started after the steps: %v", h.run.executed())
		}
		if entries := historyOf(t, h); len(entries) != 1 || entries[0].Result != "ok" {
			t.Fatalf("history = %+v", entries)
		}
	case "install":
		step := &fakeStoppedStep{pending: true}
		h, req := existingWithStep(t, step)
		h.run.on = func(cmd Command) {
			if strings.HasSuffix(cmd.String(), "stopped-step apply") {
				sendSignals(t, sigs)
			}
		}
		if _, err := h.installer.Install(ctx, req); err != nil {
			t.Fatalf("install after %v during apply: %v", sigs, err)
		}
		if !h.run.ranInOrder("(as gpuworks) stopped-step apply", "sudo systemctl restart gpuworks") {
			t.Fatalf("the service was not started after the steps: %v", h.run.executed())
		}
		if entries := historyOf(t, h); len(entries) == 0 || entries[len(entries)-1].Result != "ok" {
			t.Fatalf("history = %+v", entries)
		}
	}
	if ctx.Err() == nil {
		t.Fatal("the signals never reached the command's context")
	}
	// Given back afterwards: the command's context is no longer listening,
	// so the default action is in place again.
	if signal.Ignored(syscall.SIGINT) || signal.Ignored(syscall.SIGHUP) {
		t.Fatal("a signal stays ignored after the steps")
	}
}

// One Ctrl-C, or several signals of each kind, while the steps run: the
// command survives, the steps finish, the service starts, and success is
// reported and recorded. Without the hold the first SIGINT cancels the
// command's context (and the start after the steps fails), and the second
// kills it.
func TestStepsSurviveSignals(t *testing.T) {
	for _, command := range []string{"upgrade", "install"} {
		for name := range signalsDuringSteps {
			t.Run(command+"/"+name, func(t *testing.T) {
				child := exec.Command(os.Args[0], "-test.run=^TestStepsSurviveSignalsChild$", "-test.count=1", "-test.v")
				child.Env = append(os.Environ(), signalChildEnv+"="+command+"/"+name)
				out, err := child.CombinedOutput()
				var exited *exec.ExitError
				if errors.As(err, &exited) {
					t.Fatalf("child exited with %v:\n%s", exited.ProcessState, out)
				}
				if err != nil || !strings.Contains(string(out), "--- PASS: TestStepsSurviveSignalsChild") {
					t.Fatalf("child: %v\n%s", err, out)
				}
			})
		}
	}
}
