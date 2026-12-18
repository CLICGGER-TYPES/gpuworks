//go:build linux && dqlite

package app

import "context"

// candidateProofFailureStage names the step a member's material proof
// stopped at (ADR 0067: a check id, lower_snake). The admission journal logs
// it as failure_stage, so that a proof that keeps failing says where, also
// when the step ended "not ready" without an error (GWKS-835). It is a
// diagnostic for operators and tests, not shown to users.
type candidateProofFailureStage string

const (
	// The member is not a closed member that proves (no App, not closed,
	// a legacy closed member, or no store).
	proofStageMemberNotClosed candidateProofFailureStage = "member_not_closed"

	// candidateEnrollmentWithCause: the member's own enrollment.
	proofStageEnrollmentNoSessionRoute      candidateProofFailureStage = "enrollment_no_session_route"
	proofStageEnrollmentBundleUnreadable    candidateProofFailureStage = "enrollment_bundle_unreadable"
	proofStageEnrollmentBundleIncomplete    candidateProofFailureStage = "enrollment_bundle_incomplete"
	proofStageEnrollmentState               candidateProofFailureStage = "enrollment_state"
	proofStageEnrollmentCertificate         candidateProofFailureStage = "enrollment_certificate"
	proofStageEnrollmentDataDir             candidateProofFailureStage = "enrollment_data_dir"
	proofStageEnrollmentJoinProvenance      candidateProofFailureStage = "enrollment_join_provenance"
	proofStageEnrollmentJoinRecord          candidateProofFailureStage = "enrollment_join_record"
	proofStageEnrollmentAdmission           candidateProofFailureStage = "enrollment_admission"
	proofStageEnrollmentInvitationUnclaimed candidateProofFailureStage = "enrollment_invitation_unclaimed"
	proofStageEnrollmentRouteChanged        candidateProofFailureStage = "enrollment_route_changed"
	proofStageEnrollmentChangedDuringProof  candidateProofFailureStage = "enrollment_changed_during_proof"

	// checkJoinedStoreMaterialReadiness and proveJoinedStoreMaterial.
	proofStageInputsIncomplete   candidateProofFailureStage = "proof_inputs_incomplete"
	proofStageJoinedStore        candidateProofFailureStage = "joined_store"
	proofStageSessionEnrollment  candidateProofFailureStage = "session_enrollment"
	proofStageLocalCertificate   candidateProofFailureStage = "local_certificate"
	proofStageDataDir            candidateProofFailureStage = "data_dir"
	proofStageReceiver           candidateProofFailureStage = "receiver"
	proofStageManifestCount      candidateProofFailureStage = "manifest_count"
	proofStageMembershipGrant    candidateProofFailureStage = "membership_grant"
	proofStageMembershipTooSmall candidateProofFailureStage = "membership_too_small"
	proofStageSelfNotMember      candidateProofFailureStage = "self_not_member"
	proofStageDataSuperseded     candidateProofFailureStage = "data_superseded"
	proofStagePointers           candidateProofFailureStage = "pointers"
	proofStagePointerNotCovered  candidateProofFailureStage = "pointer_not_covered"
	proofStageOwnCanonical       candidateProofFailureStage = "own_canonical_replica"
	proofStageReceivedManifest   candidateProofFailureStage = "received_manifest"
	proofStageInstalledPaths     candidateProofFailureStage = "installed_paths"
	// A trust-root file's cached digest is older than 3W: the refresher
	// has not re-read it, and the proof does not read it inline (ADR 0109
	// decision 10, amendment of 2026-12-12). The cause carries the path,
	// the age and the limit.
	proofStageLocalDigestStale           candidateProofFailureStage = "local_digest_stale"
	proofStageRemoteQuorum               candidateProofFailureStage = "remote_quorum"
	proofStageRecheckReceivedManifest    candidateProofFailureStage = "recheck_received_manifest"
	proofStageRecheckOwnCanonical        candidateProofFailureStage = "recheck_own_canonical_replica"
	proofStageClosingGrant               candidateProofFailureStage = "closing_grant"
	proofStagePointersChangedDuringProof candidateProofFailureStage = "pointers_changed"

	// Not a proof stage: the replication pass that publishes what the proof
	// reads. Logged with the pass's failure; kept here so one list holds
	// every failure_stage value.
	passStagePersistLocalDigestMismatch candidateProofFailureStage = "persist_local_digest_mismatch"
)

// proofNotReadyClass is the failure class of a step that ended "not ready"
// without an error.
const proofNotReadyClass = "not_ready"

// recordCandidateProofStage keeps stage as the proof's failure unless an
// earlier step already named one. cause is the step's error, nil when it
// ended "not ready" without one.
func recordCandidateProofStage(ctx context.Context, stage candidateProofFailureStage, cause error) {
	recorder, ok := ctx.Value(candidateProofMetricsKey{}).(*candidateProofRecorder)
	if !ok || recorder == nil {
		return
	}
	class := proofNotReadyClass
	if reason := peerUnansweredReasonOf(cause); reason != "" {
		// A peer's answer that was no verdict, by its reason: holds_no_copy
		// or serves_no_route.
		class = reason
	} else if cause != nil {
		class = closedMemberErrorClass(cause)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.metrics.FailureStage == "" {
		recorder.metrics.FailureStage = string(stage)
		recorder.metrics.FailureClass = class
		recorder.cause = cause
	}
}
