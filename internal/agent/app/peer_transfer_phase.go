package app

import (
	"log/slog"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Capture the originating sender rather than emitting old transfer facts on a
// replacement control session after a reconnect.
func (l *nodeLink) peerTransferPhaseReporter(log *slog.Logger, enabled bool, id, transport string) func(string) {
	epoch := l.captureObservationConnection()
	return func(phase string) {
		if !enabled || id == "" || (phase != "connected" && phase != "confirming") {
			return
		}
		l.mu.Lock()
		if epoch == 0 || l.observationConnectionEpoch != epoch || l.send == nil {
			l.mu.Unlock()
			return
		}
		send := l.send
		l.mu.Unlock()
		if err := send(proto.TPeerTransferPhase, proto.PeerTransferPhase{TransferID: id, Transport: transport, Phase: phase}); err != nil {
			if log != nil {
				log.Debug("peer transfer phase unavailable", "transfer", id, "phase", phase, "err", err)
			}
		}
	}
}
