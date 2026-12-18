package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// A sleep or wake request is answered by the engine's API process, which
// outlives its engine core: when the container's memory cgroup kills the core
// during an L1 sleep, vLLM's API server closes its listening socket and then
// waits for its open connections to close, and the only one open is the
// agent's own request, which it never answers. The request would hang until
// sleepOrderTimeout while the container keeps running. So while it waits, the
// agent watches the container and the API port, and gives the request up as
// soon as the engine is gone (ADR 0121, amendment of 2026-12-06).
var (
	// sleepWatchInterval is how often the container and the port are looked at.
	sleepWatchInterval = 5 * time.Second
	// engineDeathExitWait is how long a container whose engine died is given
	// to exit before it is reported with what is known.
	engineDeathExitWait = 30 * time.Second
)

// sleepWatchRefusals is how many refused connections in a row mean the API
// server is gone: one may be a restart of the listener, three are not.
const sleepWatchRefusals = 3

// engineDied is why a sleep or wake request was given up: the engine's
// container stopped, the runtime reported it killed for memory, or its API
// port kept refusing connections.
type engineDied struct {
	reason string
	// oomKilled: the runtime reported the container killed for memory.
	oomKilled bool
}

func (d *engineDied) Error() string { return "the engine died during the request: " + d.reason }

// watchEngine returns a context for a sleep or wake request of spec that is
// cancelled, with an *engineDied cause, once the engine is seen dead. stop
// ends the watch and waits for its goroutine to exit, so nothing of the watch
// runs after the request returns; it must be called when the request returns.
func (e *Engine) watchEngine(ctx context.Context, spec proto.InstanceDesiredState) (context.Context, func()) {
	watched, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	exited := make(chan struct{})
	// Read the interval here, not in the goroutine: the goroutine may not have
	// started by the time the request returns.
	interval := sleepWatchInterval
	go func() {
		defer close(exited)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		refused := 0
		for {
			select {
			case <-done:
				return
			case <-watched.Done():
				return
			case <-ticker.C:
				if died := e.engineDeadNow(watched, spec, &refused); died != nil {
					cancel(died)
					return
				}
			}
		}
	}()
	return watched, func() {
		close(done)
		cancel(nil)
		<-exited
	}
}

// engineDeadNow looks once at the engine of spec. A runtime that cannot be
// asked proves nothing, and neither does a port that answers or fails for
// another reason; refused counts the refusals in a row across looks.
func (e *Engine) engineDeadNow(ctx context.Context, spec proto.InstanceDesiredState, refused *int) *engineDied {
	if driver := e.Driver(); driver != nil {
		st, err := driver.Status(ctx, containerName(spec.UUID))
		switch {
		case err != nil:
		case !st.Exists:
			return &engineDied{reason: "its container is gone"}
		case st.OOMKilled:
			return &engineDied{reason: "its container was killed for memory", oomKilled: true}
		case !st.Running:
			return &engineDied{reason: fmt.Sprintf("its container exited (code %d)", st.ExitCode)}
		}
	}
	if !apiPortRefuses(ctx, spec) {
		*refused = 0
		return nil
	}
	*refused++
	if *refused < sleepWatchRefusals {
		return nil
	}
	return &engineDied{reason: fmt.Sprintf("its API port refused %d connections in a row", *refused)}
}

// apiPortRefuses dials the address the health check asks (engineHealthRequest)
// and says whether the connection was refused: nothing listens there.
func apiPortRefuses(ctx context.Context, spec proto.InstanceDesiredState) bool {
	req, err := engineHealthRequest(ctx, spec)
	if err != nil {
		return false
	}
	dialCtx, cancel := context.WithTimeout(ctx, engineHealthTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", req.URL.Host)
	if err != nil {
		return errors.Is(err, syscall.ECONNREFUSED)
	}
	_ = conn.Close()
	return false
}

// diedDuring is the *engineDied cause of a request's context once it ended,
// nil when the engine was not seen dead.
func diedDuring(ctx context.Context) *engineDied {
	var died *engineDied
	if errors.As(context.Cause(ctx), &died) {
		return died
	}
	return nil
}

// deadEngineFailure is the failure of an instance whose engine died during a
// sleep or wake request in phase. A container that stopped (waited for up to
// engineDeathExitWait) is reported by why it stopped, or as disappeared. A
// container still running is reported killed for memory when the runtime
// said so, and otherwise with fallbackCode, the code the request failed with
// before. what names the request in the message.
func (e *Engine) deadEngineFailure(ctx context.Context, spec proto.InstanceDesiredState, died *engineDied, phase, fallbackCode, what string) (proto.RuntimeFailure, string) {
	name := containerName(spec.UUID)
	st, stopped := e.awaitStop(ctx, name)
	if stopped && !st.Exists {
		return proto.RuntimeFailure{Code: proto.ErrorContainerDisappeared, Phase: phase}, "container disappeared during the " + what + " (removed outside the agent)"
	}
	if stopped {
		// A stopped container keeps its OOM flag, so exitedFailure tells an
		// OOM kill from another exit.
		return e.exitedFailure(ctx, name, st, spec, phase,
			fmt.Sprintf("container OOM-killed during the %s (code %d)", what, st.ExitCode),
			fmt.Sprintf("container exited during the %s (code %d)", what, st.ExitCode))
	}
	if died.oomKilled || st.OOMKilled {
		failure := proto.RuntimeFailure{Code: proto.ErrorContainerOOMKilled, OOMKilled: true, Phase: phase}
		e.attachOutput(ctx, name, spec.VRAMLimitBytes, &failure, false)
		return failure, "container OOM-killed during the " + what
	}
	failure := proto.RuntimeFailure{Code: fallbackCode, Phase: phase, Detail: died.Error()}
	e.attachOutput(ctx, name, spec.VRAMLimitBytes, &failure, false)
	return failure, what + " failed: " + died.Error()
}

// awaitStop waits up to engineDeathExitWait for the container to stop
// running, by exiting or going away, and returns what the runtime last said;
// stopped is false when it still runs, or when the runtime could not be
// asked.
func (e *Engine) awaitStop(ctx context.Context, name string) (st runtime.Status, stopped bool) {
	driver := e.Driver()
	if driver == nil {
		return st, false
	}
	deadline := time.Now().Add(engineDeathExitWait)
	for {
		got, err := driver.Status(ctx, name)
		if err == nil {
			st = got
			if !got.Running {
				return got, true
			}
		}
		if !time.Now().Before(deadline) {
			return st, false
		}
		timer := time.NewTimer(min(time.Second, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return st, false
		case <-timer.C:
		}
	}
}
