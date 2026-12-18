package dto

import "time"

// MemberProofRenewals summarizes material-proof renewals that exceeded the
// member's storage-tier slow-renewal budget S (ADR 0109 decision 10) since
// process start, together with the latest slow renewal's stage breakdown so
// operators can diagnose proof_headroom proactively.
type MemberProofRenewals struct {
	SlowCount        uint64                   `json:"slow_count"`
	Tier             string                   `json:"tier"`
	SlowRenewalMS    int64                    `json:"slow_renewal_ms"`
	LastTotalMS      int64                    `json:"last_total_ms"`
	LastReady        bool                     `json:"last_ready"`
	LastFailureStage string                   `json:"last_failure_stage,omitempty"`
	LastStages       MemberProofRenewalStages `json:"last_stages"`
	LastObservedAt   time.Time                `json:"last_observed_at"`
}

// MemberProofRenewalStages holds the cumulative per-stage durations in
// milliseconds observed during a slow candidate material proof renewal.
type MemberProofRenewalStages struct {
	EnrollmentMS      int64 `json:"enrollment_ms"`
	DigestAdmissionMS int64 `json:"digest_admission_ms"`
	MembershipGrantMS int64 `json:"membership_grant_ms"`
	PointerCheckMS    int64 `json:"pointer_check_ms"`
	LocalHashMS       int64 `json:"local_hash_ms"`
	InstalledPathsMS  int64 `json:"installed_paths_ms"`
	RemoteBatchMS     int64 `json:"remote_batch_ms"`
	RemoteProbeMS     int64 `json:"remote_probe_ms"`
}
