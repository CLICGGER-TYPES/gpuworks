package dto

import "time"

// MemberStorageHeadroom is a member's sampled data directory headroom
// (docs/adr/0109-member-serving-state.md, decision 7): level (ok, low,
// critical), filesystem available and total bytes, required and critical
// thresholds derived from the latest Raft snapshot size, sample timestamp,
// and the member_storage_headroom diagnostics check.
type MemberStorageHeadroom struct {
	Level          string           `json:"level"`
	AvailableBytes int64            `json:"available_bytes"`
	TotalBytes     int64            `json:"total_bytes"`
	RequiredBytes  int64            `json:"required_bytes"`
	CriticalBytes  int64            `json:"critical_bytes"`
	SampledAt      time.Time        `json:"sampled_at"`
	Check          *DiagnosticCheck `json:"check,omitempty"`
}
