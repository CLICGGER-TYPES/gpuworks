package app

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/hostsim"
	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/selflog"
)

// nodeLogs owns instance log shipping, node infrastructure logs, agent
// self-logs, the bounded log outbox, logtail streaming, diagnostics archives,
// and debug sessions (ADR 0066).
type nodeLogs struct {
	wired sync.Once
	deps  logDeps

	// instanceLogs is the per-instance log shipping state that container
	// removals drain (logshipper.go).
	instanceLogs instanceLogs
	// out holds log batches the node could not send yet (logoutbox.go).
	outOnce sync.Once
	out     *logOutbox
	// followerRestarts counts container-restart-style stream ends of the
	// per-instance log followers; every restart is a short shipping gap.
	followerRestarts atomic.Int64
	// noiseDropped counts scraper access-log lines dropped before shipping.
	noiseDropped atomic.Int64
	// nodeDropped counts node log lines dropped over the rate cap.
	nodeDropped atomic.Int64
	// journal streams node infrastructure logs: Config.NodeLogs, or the
	// host's journald when that is nil.
	journal NodeLogSource
	// selfLog captures the agent's own warn+ slog records; nil disables the
	// self-log follower.
	selfLog *selflog.Collector
	// debugLog opens debug sessions (debug_session.go); nil answers them as
	// unsupported.
	debugLog *debuglog.Tee
}

type logDeps struct {
	log      func() *slog.Logger
	stateDir func() string
	logDir   func() string
	prober   func() gpu.Prober
	engine   func() *engine.Engine
	host     func() *hostsim.Host
	emit     func(string, any)
	sender   func() conn.SendFunc
}

func (n *NodeRuntime) logWork() *nodeLogs {
	n.logs.wired.Do(func() {
		n.logs.deps = logDeps{
			log:      func() *slog.Logger { return n.log },
			stateDir: func() string { return n.stateDir },
			logDir:   func() string { return n.logDir },
			prober:   func() gpu.Prober { return n.prober },
			engine:   func() *engine.Engine { return n.engine },
			host:     func() *hostsim.Host { return n.host },
			emit:     func(t string, d any) { n.link.emit(n.log, n.logWork(), t, d) },
			sender:   n.link.sender,
		}
	})
	return &n.logs
}

var logHandlers = map[string]func(*nodeLogs, context.Context, json.RawMessage) (any, error){
	proto.RPCDebugStart: (*nodeLogs).rpcDebugStart,
	proto.RPCDebugStop:  (*nodeLogs).rpcDebugStop,
}

func (l *nodeLogs) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := logHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(l, ctx, raw) }
	}
	return nil
}

func (l *nodeLogs) setSources(journal NodeLogSource, selfLog *selflog.Collector, debugLog *debuglog.Tee) {
	l.journal = journal
	l.selfLog = selfLog
	l.debugLog = debugLog
}

// streamLogs writes the instance container's last 200 lines and then follows
// it (logFollow) until ctx ends, a write fails, or the follow ends with a
// reason, returned as a *proto.LogtailEnd for the stream's end frame.
func (l *nodeLogs) streamLogs(ctx context.Context, ref string, follow bool, w io.Writer) error {
	eng := l.deps.engine()
	if eng == nil || eng.Driver() == nil {
		return &proto.LogtailEnd{Code: proto.ErrorLogFollowNoRuntime}
	}
	driver, name := eng.Driver(), eng.ContainerNameFor(ref)
	bw := bufio.NewWriter(w)
	mask := newInstanceMask(eng, ref)
	write := func(line containerLine) error {
		_, _ = bw.WriteString(line.masked)
		_ = bw.WriteByte('\n')
		return bw.Flush()
	}
	if !follow {
		lines, err := readLogFrom(ctx, driver, name, mask, logPosition{}, 200)
		if err != nil {
			return err
		}
		for _, line := range lines {
			if err := write(line); err != nil {
				return err
			}
		}
		return nil
	}
	fl := &logFollow{driver: driver, container: name, mask: mask, tail: 200, state: &logFollowState{}, wait: l.instanceLogs.readerWait, deliver: write}
	return fl.run(ctx)
}
