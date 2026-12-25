package dto

import "time"

// MemorySinceLeaderChange names why a memory-only read begins at Since:
// the serving control-plane member started a new leadership term after a
// leader change (ADR 0120 decision 8).
const MemorySinceLeaderChange = "leader_change"

// MemoryScope names when the serving control-plane member's current leadership
// term began for a read answered solely from process memory (ADR 0120 decision
// 8). Both fields are omitted on a single server, where there is no leadership
// term. Clients display the origin whenever Since is set without inferring
// cluster membership themselves.
type MemoryScope struct {
	Since       *time.Time `json:"since,omitempty"`
	SinceReason string     `json:"since_reason,omitempty"`
}

// AgentRejectList answers GET /api/v1/agent/rejects: the recent handshake
// refusals this member holds in memory, and on a cluster leader when its
// current leadership term began.
type AgentRejectList struct {
	List[AgentReject]
	MemoryScope
}

// LeaderChange says why the leadership moved to the member that answers
// (ADR 0120 decision 8): a code with its parameters, when the member took
// over, and whether the console raised it above its pages when it was read
// (ConsoleManifest.LeaderChangeNotice says so now). Only the change
// event stream's first frame carries it, and only for a platform
// administrator: it names the members by address.
type LeaderChange struct {
	At     time.Time `json:"at"`
	Notice bool      `json:"notice"`
	ProductMessage
}
