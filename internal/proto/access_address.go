package proto

import "encoding/json"

// Control-message envelope types for agent access-address convergence
// (ADR 0153 decision 8).
const (
	// TAccessAddress pushes desired access-address state from server to agent.
	TAccessAddress = "access.address"
	// TAccessAddressVerify asks the server to validate an entry-proof body
	// collected by the agent over the candidate access address.
	TAccessAddressVerify = "access.address.verify"
	// TAccessAddressVerifyResult returns the server's verification verdict
	// carrying the matching request Envelope.ID.
	TAccessAddressVerifyResult = "access.address.verify.result"
	// TAccessAddressStatus reports the agent's current access-address state
	// whenever it changes (probe failure, downgrade refusal, non-persistable
	// config, revert, etc.).
	TAccessAddressStatus = "access.address.status"
)

// CapAccessAddress is advertised in Hello.Caps by agents that support
// server-driven access-address convergence (ADR 0153 decision 8).
const CapAccessAddress = "access_address"

// Desired access-address states carried by AccessAddress.State.
const (
	AccessAddressStateSet     = "set"
	AccessAddressStatePending = "pending"
	AccessAddressStateUnset   = "unset"
)

// Convergence states reported by agents or derived by the server for each node.
const (
	AccessAddressNodeConverged          = "converged"
	AccessAddressNodeSwitching          = "switching"
	AccessAddressNodeProbeFailed        = "probe_failed"
	AccessAddressNodeReverted           = "reverted"
	AccessAddressNodeNotPersistable     = "not_persistable"
	AccessAddressNodeEntryReapply       = "entry_reapply"
	AccessAddressNodeOffline            = "offline"
	AccessAddressNodeAgentUpgradeNeeded = "agent_upgrade_needed"
	AccessAddressNodeDowngradeRefused   = "downgrade_refused"
	AccessAddressNodeNotApplicable      = "not_applicable"
	AccessAddressNodeStranded           = "stranded"
)

// Structured failure / classification reasons reported by agents in
// AccessAddressStatus.Reason and AccessAddressVerifyResult.Reason.
const (
	AccessAddressReasonDNS              = "dns"
	AccessAddressReasonConnect          = "connect"
	AccessAddressReasonTimeout          = "timeout"
	AccessAddressReasonTLS              = "tls"
	AccessAddressReasonPinMismatch      = "pin_mismatch"
	AccessAddressReasonProofRejected    = "proof_rejected"
	AccessAddressReasonConnectionClosed = "connection_closed"
	AccessAddressReasonRejected         = "rejected"
	AccessAddressReasonRateLimited      = "rate_limited"
	AccessAddressReasonSessionLost      = "session_lost"
	AccessAddressReasonBusy             = "busy"
	AccessAddressReasonNoConfigFile     = "no_config_file"
	AccessAddressReasonFlagOverride     = "flag_override"
	AccessAddressReasonEnvOverride      = "env_override"
	AccessAddressReasonOther            = "other"
)

// Agent access-address product error codes (ADR 0153 decision 8).
const (
	ErrorAgentAccessAddressNotPersistable   = "AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE"
	ErrorAgentAccessAddressDowngradeRefused = "AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED"
	ErrorAgentAccessAddressProbeFailed      = "AGENT_ACCESS_ADDRESS_PROBE_FAILED"
	ErrorAgentAccessAddressReverted         = "AGENT_ACCESS_ADDRESS_REVERTED"
	ErrorAgentAccessAddressStranded         = "AGENT_ACCESS_ADDRESS_STRANDED"
)

// DoctorCheckAccessAddress is the doctor check ID reporting a stranded
// access-address switch.
const DoctorCheckAccessAddress = "access_address"

// AccessAddress is the server-to-agent desired access-address payload carried
// in Registered.AccessAddress and TAccessAddress envelopes.
type AccessAddress struct {
	// State is AccessAddressStateSet, AccessAddressStatePending, or
	// AccessAddressStateUnset.
	State string `json:"state"`
	// URL is the normalized access address when State == AccessAddressStateSet.
	URL string `json:"url,omitempty"`
	// Pins are lowercase hex SHA-256 digests of the TLS leaf SPKIs observed by
	// the server for an https URL.
	Pins []string `json:"pins,omitempty"`
	// Retry tells an agent that gave up after 3 reverts to clear its revert
	// count and backoff and try switching again.
	Retry bool `json:"retry,omitempty"`
	// ReportedReverts acknowledges the highest revert count the server has
	// audited for the agent's current switch attempt, letting the agent stop
	// re-sending its revert notice.
	ReportedReverts int `json:"reported_reverts,omitempty"`
}

// AccessAddressStatus is the agent-to-server convergence status carried in
// Hello.AccessAddress and TAccessAddressStatus envelopes.
type AccessAddressStatus struct {
	// URL is the target access address this report refers to.
	URL string `json:"url,omitempty"`
	// State is one of AccessAddressNode*.
	State string `json:"state,omitempty"`
	// Code is one of AgentAccessAddress* when State describes a failure,
	// refusal, revert, or non-persistable configuration.
	Code string `json:"code,omitempty"`
	// Reason is a structured AccessAddressReason* value.
	Reason string `json:"reason,omitempty"`
	// Reverts is how many times this agent reverted from URL back to Previous.
	Reverts int `json:"reverts,omitempty"`
	// ProbeOK reports whether the Step-1 reachability + entry-proof + smoke
	// probe succeeded against URL (including on non-persistable agents such as
	// Kubernetes DaemonSet pods).
	ProbeOK bool `json:"probe_ok,omitempty"`
	// SwitchedAt is the Unix timestamp (seconds) when the agent switched to URL,
	// used to deduplicate revert audit records across restarts.
	SwitchedAt int64 `json:"switched_at,omitempty"`
	// Previous is the server URL the agent switched from.
	Previous string `json:"previous,omitempty"`
}

// AccessAddressVerifyRequest is sent by an agent over its authenticated ctrl
// session asking the server to verify the entry-proof body returned by URL.
type AccessAddressVerifyRequest struct {
	URL   string          `json:"url"`
	Nonce string          `json:"nonce"`
	Proof json.RawMessage `json:"proof"`
}

// AccessAddressVerifyResult is the server's reply to AccessAddressVerifyRequest
// carrying the same Envelope.ID.
type AccessAddressVerifyResult struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}
