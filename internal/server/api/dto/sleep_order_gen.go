package dto

// NodeSleepOrderGen is whether a node's agent echoes sleep/wake command
// generation numbers (proto.CapSleepOrderGen). Status is supported,
// unsupported or unknown (the node is offline); Code is AGENT_UPGRADE_REQUIRED
// when an online agent predates the capability.
type NodeSleepOrderGen struct {
	Status string `json:"status"`
	Code   string `json:"code,omitempty"`
}
