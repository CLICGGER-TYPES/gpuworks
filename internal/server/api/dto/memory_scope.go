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
