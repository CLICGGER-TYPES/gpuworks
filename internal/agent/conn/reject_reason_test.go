package conn

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Every reason the server rejects a handshake with is reported and logged by
// its name, so the server's connection diagnostics and the agent's log say
// why; a reason this agent does not know reads as transport.
//
//	go test ./internal/agent/conn -run '^TestEveryRejectReasonIsReportedByName$' -count=1 -v
func TestEveryRejectReasonIsReportedByName(t *testing.T) {
	for _, reason := range []string{proto.RejectBadToken, proto.RejectProtoMismatch, proto.RejectStaleSession, proto.RejectGrowthRefused} {
		if got := connectionReason(&RejectError{Reason: reason}); got != reason {
			t.Errorf("connectionReason(%s) = %q", reason, got)
		}
		if got := safeRejectReason(reason); got != reason {
			t.Errorf("safeRejectReason(%s) = %q", reason, got)
		}
	}
	for _, unknown := range []string{"made_up", "GROWTH_REFUSED", ""} {
		if got := connectionReason(&RejectError{Reason: unknown}); got != "transport" {
			t.Errorf("connectionReason(%q) = %q, want transport", unknown, got)
		}
		if got := safeRejectReason(unknown); got != "transport" {
			t.Errorf("safeRejectReason(%q) = %q, want transport", unknown, got)
		}
	}
}
