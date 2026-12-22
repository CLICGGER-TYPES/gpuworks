//go:build linux && dqlite

package materials

import (
	"context"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// CandidateProofFailureStage names the step a member's material proof
// stopped at (ADR 0067: a check id, lower_snake). The admission journal logs
// it as failure_stage, so that a proof that keeps failing says where, also
// when the step ended "not ready" without an error (GWKS-835). It is a
// diagnostic for operators and tests, not shown to users.
type CandidateProofFailureStage string

const (
	// The member is not a closed member that proves (no App, not closed,
	// a legacy closed member, or no store).
	ProofStageMemberNotClosed CandidateProofFailureStage = "member_not_closed"

	// candidateEnrollmentWithCause: the member's own enrollment.
	ProofStageEnrollmentNoSessionRoute      CandidateProofFailureStage = "enrollment_no_session_route"
	ProofStageEnrollmentBundleUnreadable    CandidateProofFailureStage = "enrollment_bundle_unreadable"
	ProofStageEnrollmentBundleIncomplete    CandidateProofFailureStage = "enrollment_bundle_incomplete"
	ProofStageEnrollmentState               CandidateProofFailureStage = "enrollment_state"
	ProofStageEnrollmentCertificate         CandidateProofFailureStage = "enrollment_certificate"
	ProofStageEnrollmentDataDir             CandidateProofFailureStage = "enrollment_data_dir"
	ProofStageEnrollmentJoinProvenance      CandidateProofFailureStage = "enrollment_join_provenance"
	ProofStageEnrollmentJoinRecord          CandidateProofFailureStage = "enrollment_join_record"
	ProofStageEnrollmentAdmission           CandidateProofFailureStage = "enrollment_admission"
	ProofStageEnrollmentInvitationUnclaimed CandidateProofFailureStage = "enrollment_invitation_unclaimed"
	ProofStageEnrollmentRouteChanged        CandidateProofFailureStage = "enrollment_route_changed"
	ProofStageEnrollmentChangedDuringProof  CandidateProofFailureStage = "enrollment_changed_during_proof"

	// checkJoinedStoreMaterialReadiness and proveJoinedStoreMaterial.
	ProofStageInputsIncomplete   CandidateProofFailureStage = "proof_inputs_incomplete"
	ProofStageJoinedStore        CandidateProofFailureStage = "joined_store"
	ProofStageSessionEnrollment  CandidateProofFailureStage = "session_enrollment"
	ProofStageLocalCertificate   CandidateProofFailureStage = "local_certificate"
	ProofStageDataDir            CandidateProofFailureStage = "data_dir"
	ProofStageReceiver           CandidateProofFailureStage = "receiver"
	ProofStageManifestCount      CandidateProofFailureStage = "manifest_count"
	ProofStageMembershipGrant    CandidateProofFailureStage = "membership_grant"
	ProofStageMembershipTooSmall CandidateProofFailureStage = "membership_too_small"
	ProofStageSelfNotMember      CandidateProofFailureStage = "self_not_member"
	ProofStageDataSuperseded     CandidateProofFailureStage = "data_superseded"
	ProofStagePointers           CandidateProofFailureStage = "pointers"
	ProofStagePointerNotCovered  CandidateProofFailureStage = "pointer_not_covered"
	ProofStageOwnCanonical       CandidateProofFailureStage = "own_canonical_replica"
	ProofStageReceivedManifest   CandidateProofFailureStage = "received_manifest"
	ProofStageInstalledPaths     CandidateProofFailureStage = "installed_paths"
	// A trust-root file's cached digest is older than 3W: the refresher
	// has not re-read it, and the proof does not read it inline (ADR 0109
	// decision 10, amendment of 2026-12-12). The cause carries the path,
	// the age and the limit.
	ProofStageLocalDigestStale           CandidateProofFailureStage = "local_digest_stale"
	ProofStageRemoteQuorum               CandidateProofFailureStage = "remote_quorum"
	ProofStageRecheckReceivedManifest    CandidateProofFailureStage = "recheck_received_manifest"
	ProofStageRecheckOwnCanonical        CandidateProofFailureStage = "recheck_own_canonical_replica"
	ProofStageClosingGrant               CandidateProofFailureStage = "closing_grant"
	ProofStagePointersChangedDuringProof CandidateProofFailureStage = "pointers_changed"

	// Not a proof stage: the replication pass that publishes what the proof
	// reads. Logged with the pass's failure; kept here so one list holds
	// every failure_stage value.
	PassStagePersistLocalDigestMismatch CandidateProofFailureStage = "persist_local_digest_mismatch"
)

// ProofNotReadyClass is the failure class of a step that ended "not ready"
// without an error.
const ProofNotReadyClass = "not_ready"

// RecordCandidateProofStage keeps stage as the proof's failure unless an
// earlier step already named one. cause is the step's error, nil when it
// ended "not ready" without one.
func RecordCandidateProofStage(ctx context.Context, stage CandidateProofFailureStage, cause error) {
	recorder, ok := ctx.Value(CandidateProofMetricsKey{}).(*CandidateProofRecorder)
	if !ok || recorder == nil {
		return
	}
	class := ProofNotReadyClass
	if reason := PeerUnansweredReasonOf(cause); reason != "" {
		// A peer's answer that was no verdict, by its reason: holds_no_copy
		// or serves_no_route.
		class = reason
	} else if cause != nil {
		class = materialmodel.ClosedMemberErrorClass(cause)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.metrics.FailureStage == "" {
		recorder.metrics.FailureStage = string(stage)
		recorder.metrics.FailureClass = class
		recorder.cause = cause
	}
}
