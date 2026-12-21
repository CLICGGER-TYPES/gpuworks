package app

import (
	"errors"
	"log/slog"
	"sync"

	"gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodeLink holds the composition root's bound control-plane connection,
// connection epoch, pending benchmark status queue, and outbound progress gate.
type nodeLink struct {
	mu   sync.Mutex
	send conn.SendFunc // nil when offline
	// observationConnectionEpoch changes on every Bind and Unbind. Runtime
	// inspection captures it before doing I/O, then may report only through the
	// sender belonging to that same epoch.
	observationConnectionEpoch uint64
	benchPending               []proto.BenchmarkStatus
	// progress bounds outbound status traffic to one report per second per
	// object. Milestones and terminal states bypass it; see progressGate.
	progress *progressGate
}

func (l *nodeLink) gate() *progressGate {
	l.mu.Lock()
	if l.progress == nil {
		l.progress = newProgressGate()
	}
	p := l.progress
	l.mu.Unlock()
	return p
}

func (l *nodeLink) bind(send conn.SendFunc, flushLogs func()) {
	l.mu.Lock()
	l.observationConnectionEpoch++
	l.send = send
	pending := append([]proto.BenchmarkStatus(nil), l.benchPending...)
	l.benchPending = nil
	l.mu.Unlock()
	for i, st := range pending {
		if err := send(proto.TStatusBenchmark, st); err != nil {
			l.mu.Lock()
			l.benchPending = append(pending[i:], l.benchPending...)
			l.mu.Unlock()
			return
		}
	}
	// A backlog can be megabytes; the connection's loops must not wait for it.
	go flushLogs()
}

func (l *nodeLink) unbind() {
	l.mu.Lock()
	l.observationConnectionEpoch++
	l.send = nil
	l.mu.Unlock()
}

func (l *nodeLink) sender() conn.SendFunc {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.send
}

func (l *nodeLink) captureObservationConnection() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.send == nil {
		return 0
	}
	return l.observationConnectionEpoch
}

func (l *nodeLink) reportRuntimeObservation(log *slog.Logger, epoch uint64, st proto.InstanceStatus) bool {
	l.mu.Lock()
	if epoch == 0 || epoch != l.observationConnectionEpoch || l.send == nil {
		l.mu.Unlock()
		return false
	}
	send := l.send
	l.mu.Unlock()
	if err := send(proto.TStatusInstance, st); err != nil {
		if log != nil {
			log.Warn("emit runtime observation failed", "err", err)
		}
		return false
	}
	return true
}

func (l *nodeLink) emit(log *slog.Logger, logs *nodeLogs, t string, d any) {
	if batch, ok := d.(proto.LogBatch); ok && t == proto.TLogs {
		logs.outbox().enqueue(batch)
		logs.flushLogs()
		return
	}
	l.mu.Lock()
	send := l.send
	l.mu.Unlock()
	if send == nil {
		if log != nil {
			log.Warn("emit dropped: no bound connection", "t", t)
		}
		return // offline; server will re-sync on reconnect
	}
	if err := send(t, d); err != nil {
		if errors.Is(err, conn.ErrTelemetryUnavailable) {
			// Metrics while the data lane is not attached: dropped by
			// design (ADR 0064), on every collector tick of an outage.
			return
		}
		if log != nil {
			log.Warn("emit failed", "t", t, "err", err)
		}
	}
}

// reportInstance is the only path an instance status takes to the server, so it
// is where the one-report-per-second bound is enforced. A state or phase change
// and a terminal state go out immediately; everything between them is progress.
func (l *nodeLink) reportInstance(log *slog.Logger, logs *nodeLogs, onFail func(string), st proto.InstanceStatus) {
	if st.RuntimeObservation != nil && st.State == "" {
		// Runtime observations must enter through reportRuntimeObservation with
		// an epoch captured before inspect. Keeping a current-sender fallback
		// here would allow a future caller to move old facts onto a new session.
		if log != nil {
			log.Warn("runtime observation dropped without connection epoch", "uuid", st.UUID)
		}
		return
	}
	terminal := st.State == proto.InstFailed || st.State == proto.InstStopped
	if st.State == proto.InstFailed && onFail != nil {
		onFail(st.UUID)
	}
	l.gate().report("instance\x00"+st.UUID, st.State+"\x00"+st.Phase, terminal, func() {
		l.emit(log, logs, proto.TStatusInstance, st)
	})
}

// reportImageNode carries catalog image transfers, whose pull output and
// archive download progress are as verbose as an instance's.
func (l *nodeLink) reportImageNode(log *slog.Logger, logs *nodeLogs, st proto.ImageNodeStatus) {
	terminal := st.State == "present" || st.State == "failed"
	l.gate().report("image\x00"+st.ImageRef, st.State, terminal, func() {
		l.emit(log, logs, proto.TStatusImageNode, st)
	})
}

func (l *nodeLink) reportBenchmark(st proto.BenchmarkStatus) {
	l.mu.Lock()
	send := l.send
	if send == nil {
		l.queueBenchmarkStatusLocked(st)
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	if err := send(proto.TStatusBenchmark, st); err != nil {
		l.mu.Lock()
		l.queueBenchmarkStatusLocked(st)
		l.mu.Unlock()
	}
}

func (l *nodeLink) queueBenchmarkStatusLocked(st proto.BenchmarkStatus) {
	const maxPending = 1024
	if len(l.benchPending) >= maxPending {
		copy(l.benchPending, l.benchPending[len(l.benchPending)-maxPending+1:])
		l.benchPending = l.benchPending[:maxPending-1]
	}
	l.benchPending = append(l.benchPending, st)
}
