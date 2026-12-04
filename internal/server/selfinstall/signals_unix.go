//go:build unix

package selfinstall

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// stepSignals are the signals a command that runs stopped-service steps
// does not die of while the steps change the data (docs/adr/0093 amendment
// R2): a Ctrl-C, a closed terminal, a plain kill.
var stepSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// holdSignals makes this process ignore SIGINT, SIGTERM and SIGHUP, however
// many arrive, until the returned function gives them back to whatever
// handled them before (cli's cmdContext, or the default action). They are
// caught and dropped rather than set to SIG_IGN: an ignored disposition
// would be inherited by every command the steps start, and those must still
// stop when the operator sends SIGTERM to their process group.
func holdSignals() func() {
	caught := make(chan os.Signal, 8)
	done := make(chan struct{})
	signal.Notify(caught, stepSignals...)
	go func() {
		for {
			select {
			case <-caught:
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(caught)
		close(done)
	}
}

// ownProcessGroup puts c in a process group of its own, so the terminal's
// SIGINT and SIGHUP do not reach it; its pgid is its pid.
func ownProcessGroup(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.Setpgid = true
}

// terminateOnCancel makes cancelling c send SIGTERM, not SIGKILL: the
// command stops at its next checkpoint, where SIGKILL would leave its work
// half done.
func terminateOnCancel(c *exec.Cmd) {
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
}
