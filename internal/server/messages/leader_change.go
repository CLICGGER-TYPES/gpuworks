package messages

import (
	"fmt"
	"time"
)

// Why the control plane's leader changed, as the new leader answers it
// (docs/adr/0120-member-local-data-in-a-cluster.md, decision 8). The other
// reasons are the codes of the handovers themselves:
// ErrorClusterLeadershipHandedOver (a planned stop),
// ErrorClusterLeadershipHandedOverAfterStall and
// ErrorClusterLeadershipHandedOverForStorage.
const (
	// LeaderChangeOnRequest: {from} handed the leadership to {to} because an
	// upgrade or a membership change asked for it.
	LeaderChangeOnRequest = "CLUSTER_LEADERSHIP_HANDED_OVER_ON_REQUEST"
	// LeaderChangeSilentLeader: {to} heard nothing from the leader {from} for
	// {silent_ms} ms, longer than its {election_timeout_ms} ms election
	// timeout, and was elected.
	LeaderChangeSilentLeader = "CLUSTER_LEADER_SILENT"
	// LeaderChangeRegained: {to} lost the leadership and won it back; no
	// other member led in between as far as it saw.
	LeaderChangeRegained = "CLUSTER_LEADERSHIP_REGAINED"
	// LeaderChangeUnknown: the leadership moved to {to}, from {from} when
	// that is known, and nothing the new leader was told or saw says why.
	LeaderChangeUnknown = "CLUSTER_LEADER_CHANGE_UNKNOWN"
)

// What stalled for longest on the member that handed the leadership over,
// the stall parameter of ErrorClusterLeadershipHandedOverAfterStall.
const (
	LeaderStallLogWrite = "log_write" // a write of the database log
	LeaderStallLoopLate = "loop_late" // the database process' main loop
	LeaderStallProcess  = "process"   // the server process got no CPU
)

// LeaderChange is the change of leader that began the current leadership.
// From and To name the members by address, or by id when the address is not
// known; the rest belongs to the codes that name it.
type LeaderChange struct {
	Code     string
	At       time.Time
	From, To string

	Stall                                string
	StallMS, ElectionTimeoutMS, SilentMS int64
	AvailableBytes, RequiredBytes        int64
}

// Notice reports whether the change is worth telling an administrator who
// did nothing to cause it: every change but a planned one.
func (c LeaderChange) Notice() bool {
	return c.Code != ErrorClusterLeadershipHandedOver && c.Code != LeaderChangeOnRequest
}

// Params are the code's parameters on the wire.
func (c LeaderChange) Params() map[string]any {
	params := map[string]any{"to": c.To}
	if c.From != "" {
		params["from"] = c.From
	}
	switch c.Code {
	case ErrorClusterLeadershipHandedOverAfterStall:
		params["stall"], params["stall_ms"], params["election_timeout_ms"] = c.Stall, c.StallMS, c.ElectionTimeoutMS
	case ErrorClusterLeadershipHandedOverForStorage:
		params["available_bytes"], params["required_bytes"] = c.AvailableBytes, c.RequiredBytes
	case LeaderChangeSilentLeader:
		params["silent_ms"], params["election_timeout_ms"] = c.SilentMS, c.ElectionTimeoutMS
	}
	return params
}

// Fallback is the English text for a client without the code's own.
func (c LeaderChange) Fallback() string {
	switch c.Code {
	case ErrorClusterLeadershipHandedOver:
		return fmt.Sprintf("Member %s stopped normally, so leadership moved to %s.", c.From, c.To)
	case LeaderChangeOnRequest:
		return fmt.Sprintf("Leadership was handed from %s to %s for an upgrade or a membership change.", c.From, c.To)
	case ErrorClusterLeadershipHandedOverAfterStall:
		what := "the server process got no CPU"
		switch c.Stall {
		case LeaderStallLogWrite:
			what = "the disk stalled"
		case LeaderStallLoopLate:
			what = "the database did not respond"
		}
		return fmt.Sprintf("On member %s %s for %d ms (limit %d ms), so leadership moved to %s.", c.From, what, c.StallMS, c.ElectionTimeoutMS, c.To)
	case ErrorClusterLeadershipHandedOverForStorage:
		return fmt.Sprintf("The data disk of member %s is nearly full (%d bytes free, %d needed), so leadership moved to %s.", c.From, c.AvailableBytes, c.RequiredBytes, c.To)
	case LeaderChangeSilentLeader:
		return fmt.Sprintf("Member %s heard nothing from the leader %s for %d ms (limit %d ms) and took over.", c.To, c.From, c.SilentMS, c.ElectionTimeoutMS)
	case LeaderChangeRegained:
		return fmt.Sprintf("Member %s lost the leadership for a moment and took it back; the reason is in its log.", c.To)
	}
	if c.From == "" {
		return fmt.Sprintf("Leadership moved to %s; the reason is not known. See the previous leader's log.", c.To)
	}
	return fmt.Sprintf("Leadership moved from %s to %s; the reason is not known. See the log of %s.", c.From, c.To, c.From)
}
