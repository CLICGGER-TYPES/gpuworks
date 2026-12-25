package messages

import "fmt"

// Member data directory storage headroom codes (ADR 0109 decision 7):
// logged on level edges, reported by the member_storage_headroom diagnostics
// check, and shown in the leader's administrator banner.
const (
	// ErrorMemberStorageLow: member {member} data directory has
	// {available_bytes} of {total_bytes} free, below {required_bytes}.
	ErrorMemberStorageLow = "MEMBER_STORAGE_LOW"
	// ErrorMemberStorageCritical: member {member} data directory has
	// {available_bytes} of {total_bytes} free, critically below
	// {required_bytes}.
	ErrorMemberStorageCritical = "MEMBER_STORAGE_CRITICAL"
	// CheckMemberStorageHeadroomOK: member data directory has enough room
	// for snapshots and open Raft log segments.
	CheckMemberStorageHeadroomOK = "CHECK_MEMBER_STORAGE_HEADROOM_OK"
	// CheckMemberStorageHeadroomUnknown: member data directory headroom has
	// not been sampled yet.
	CheckMemberStorageHeadroomUnknown = "CHECK_MEMBER_STORAGE_HEADROOM_UNKNOWN"

	// ErrorClusterLeadershipHandedOverForStorage: member {member} led the
	// database while its data directory headroom reached critical and
	// handed leadership over to {leader}, a voting member at level ok.
	// Logged, not returned.
	ErrorClusterLeadershipHandedOverForStorage = "CLUSTER_LEADERSHIP_HANDED_OVER_FOR_STORAGE"
	// ErrorClusterLeadershipKeptForStorage: member {member} led the
	// database while its data directory headroom reached critical and kept
	// leadership, for {reason}: no_ok_member, handed_over_recently,
	// maintenance_not_serving, node_unreachable, or not_leader. Logged, not
	// returned.
	ErrorClusterLeadershipKeptForStorage = "CLUSTER_LEADERSHIP_KEPT_FOR_STORAGE"
	// ErrorClusterLeadershipStorageHandoverRefused: member {member} chose
	// {target}, a voting member at level ok, and asked its database to hand
	// leadership over, but the transfer failed. Logged, not returned.
	ErrorClusterLeadershipStorageHandoverRefused = "CLUSTER_LEADERSHIP_STORAGE_HANDOVER_REFUSED"

	// ErrorObservabilityReplicaStorageLow: incoming live observability
	// replica sync was refused (HTTP 507) because the receiver's storage
	// headroom is low/critical or obs-replicas/ exceeded its budget (ADR 0155
	// decision 4).
	ErrorObservabilityReplicaStorageLow = "OBSERVABILITY_REPLICA_STORAGE_LOW"

	// ErrorObservabilityReplicaRestoredConflict: incoming live observability
	// replica sync was refused (HTTP 409) because the target member holds a
	// prior-generation .restored archive for that origin ID (ADR 0155).
	ErrorObservabilityReplicaRestoredConflict = "OBSERVABILITY_REPLICA_RESTORED_CONFLICT"
)

// MemberStorageHeadroomParams are the wire parameters of MEMBER_STORAGE_LOW
// and MEMBER_STORAGE_CRITICAL (ADR 0109 decision 7).
type MemberStorageHeadroomParams struct {
	Member         uint64
	AvailableBytes int64
	TotalBytes     int64
	RequiredBytes  int64
}

// Params returns the interpolation map for the code.
func (p MemberStorageHeadroomParams) Params() map[string]any {
	return map[string]any{
		"member":          p.Member,
		"available_bytes": p.AvailableBytes,
		"total_bytes":     p.TotalBytes,
		"required_bytes":  p.RequiredBytes,
	}
}

// MemberStorageHeadroomFallback is the English fallback text of a member
// storage headroom code; empty for any other code.
func MemberStorageHeadroomFallback(code string, p MemberStorageHeadroomParams) string {
	switch code {
	case ErrorMemberStorageLow:
		return fmt.Sprintf("Cluster member %d data directory storage is low (%d available of %d; %d required). Free disk space on this member.",
			p.Member, p.AvailableBytes, p.TotalBytes, p.RequiredBytes)
	case ErrorMemberStorageCritical:
		return fmt.Sprintf("Cluster member %d data directory storage is critically low (%d available of %d; %d required). Free disk space now.",
			p.Member, p.AvailableBytes, p.TotalBytes, p.RequiredBytes)
	case CheckMemberStorageHeadroomOK:
		return "Member data directory storage headroom is healthy."
	case CheckMemberStorageHeadroomUnknown:
		return "Member data directory storage headroom has not been sampled yet."
	default:
		return ""
	}
}
