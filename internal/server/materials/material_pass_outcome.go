//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// PassOutcome is what a failed replication pass, probe or check
// amounts to for the member that ran it (ADR 0095). It is a closed set: every
// error reaching the decision is one of these, and each one either leaves
// the member serving on its proof while the next pass repeats the work, or
// closes it. A failure nothing classifies is unclassified: it still closes,
// the safe default, and its id says that nobody decided it.
type PassOutcome string

const (
	// Pending: the next pass repeats the work; the member keeps serving on
	// its proof, which still runs out on its own.
	PassPendingUnpublished       PassOutcome = "pending_unpublished"        // the publication is of an earlier manifest version (ADR 0148 decision 2)
	passPendingMember            PassOutcome = "pending_member"             // a skipped member has not received the manifest yet (decision 7)
	PassPendingPeersUnbound      PassOutcome = "pending_peers_unbound"      // other configured members are not yet bound to admissions (ADR 0137 decision 21)
	PassPendingCheckpoint        PassOutcome = "pending_checkpoint"         // the database was checkpointing
	PassPendingUnreachable       PassOutcome = "pending_unreachable"        // a member did not answer, or has no HTTPS origin yet
	PassPendingUndecided         PassOutcome = "pending_undecided"          // no leader, too few answers, a commit of unknown outcome, or a manifest of another version
	PassPendingMembershipChanged PassOutcome = "pending_membership_changed" // the member list changed around this member (decision 16)
	PassPendingRewritten         PassOutcome = "pending_rewritten"          // a file of this member changed while the pass read it (ADR 0148 decision 3)
	PassPendingMaintenance       PassOutcome = "pending_maintenance"        // the cluster maintenance phase left serving or changed under the check (decision 16)

	// Closing.
	PassMemberAbsent PassOutcome = "member_absent" // this member is gone from the member list
	passCanceled     PassOutcome = "canceled"      // the caller ended the pass
	PassVerdict      PassOutcome = "verdict"       // a typed finding about the bytes or a member's refusal
	passUnclassified PassOutcome = "unclassified"  // nothing classifies the failure
)

// materialPassOutcomes is every outcome, in the order above.
var materialPassOutcomes = []PassOutcome{
	PassPendingUnpublished, passPendingMember, PassPendingPeersUnbound, PassPendingCheckpoint, PassPendingUnreachable, PassPendingUndecided, PassPendingMembershipChanged,
	PassPendingRewritten, PassPendingMaintenance,
	PassMemberAbsent, passCanceled, PassVerdict, passUnclassified,
}

// closes reports whether the outcome closes the member's business admission.
// An outcome outside the set closes.
func (o PassOutcome) closes() bool {
	switch o {
	case PassPendingUnpublished, passPendingMember, PassPendingPeersUnbound, PassPendingCheckpoint, PassPendingUnreachable, PassPendingUndecided, PassPendingMembershipChanged,
		PassPendingRewritten, PassPendingMaintenance:
		return false
	default:
		return true
	}
}

// verdict reports whether the outcome is a positive finding against this
// member (bytes differ, missing files, coded refusal, or member absent), as
// opposed to an unclassified failure or cancellation that closes admission
// only as a safe default and must not end a post-upgrade reopening hold as a
// verdict (GWKS-763).
func (o PassOutcome) Verdict() bool {
	return o == PassVerdict || o == PassMemberAbsent
}

// PassOutcomeOf classifies the failure err of a pass, a probe or a
// check. nil is no failure and has no outcome. A joined failure is pending
// only when every branch on its own is: a second cause may describe changed
// bytes or an uncertain commit, and an unavailable peer must not hide it.
// Among closing branches, a positive verdict takes precedence over an
// unclassified or canceled branch so it cannot be masked (GWKS-763).
func PassOutcomeOf(err error) PassOutcome {
	if err == nil {
		return ""
	}
	if branches, joined := materialmodel.JoinedBranches(err); joined {
		if len(branches) == 0 || slices.Contains(branches, nil) {
			return passUnclassified
		}
		outcomes := make([]PassOutcome, len(branches))
		for i, branch := range branches {
			outcomes[i] = PassOutcomeOf(branch)
		}
		if i := slices.IndexFunc(outcomes, PassOutcome.Verdict); i >= 0 {
			return outcomes[i]
		}
		if i := slices.IndexFunc(outcomes, PassOutcome.closes); i >= 0 {
			return outcomes[i]
		}
		return outcomes[0]
	}
	var pending *MemberPendingError
	var peersUnbound *materialmodel.MaterialPeersUnboundError
	var changed *MaterialMembershipChanged
	var noOrigin *MemberWithoutOrigin
	var rewritten *LocalDigestMismatchError
	switch {
	case errors.Is(err, ErrMaterialInventoryUnpublished), errors.Is(err, ErrRestartAlone), errors.Is(err, ErrMaterialSSHHostKeysTOFUAppend):
		// Nothing to compare: an earlier version's publication, no peer, or a
		// pure TOFU append on ssh-hostkeys.json awaiting republication (ADR 0148 decision 1).
		return PassPendingUnpublished
	case errors.As(err, &pending):
		return passPendingMember
	case errors.As(err, &peersUnbound):
		return PassPendingPeersUnbound
	case materialCheckpointContention(err):
		return PassPendingCheckpoint
	case PeerUnreachable(err), errors.As(err, &noOrigin):
		return PassPendingUnreachable
	case materialmodel.ReplicationUndecided.Unanswered(err), errors.Is(err, ErrManifestVersion), DigestNoVerdict(err), errors.Is(err, ErrPeerUnanswered):
		// A manifest of another version, a digest-cache check that reached
		// no verdict (stale, changed, pending, closed), or an authenticated
		// peer 404 (holds_no_copy or serves_no_route) is no answer
		// (ADR 0148 decision 2, ADR 0109 decision 10, ADR 0137 decision 7).
		return PassPendingUndecided
	case errors.As(err, &changed):
		if changed.selfAbsent {
			return PassMemberAbsent
		}
		return PassPendingMembershipChanged
	case errors.Is(err, materialmodel.ErrMaintenanceNotServing), errors.Is(err, materialmodel.ErrMaintenancePhaseChanged):
		// Cluster maintenance is cluster state, not a verdict on this member's
		// trust roots (ADR 0095 decision 16, ADR 0148 decision 3).
		return PassPendingMaintenance
	case errors.Is(err, context.Canceled):
		return passCanceled
	case errors.As(err, &rewritten), errors.Is(err, ErrOwnRewritten):
		// Checked before the verdicts: the mismatch wraps the digest
		// refusal, which is a verdict about bytes received from a peer.
		return PassPendingRewritten
	case materialPassVerdict(err):
		return PassVerdict
	}
	return passUnclassified
}

// materialPassVerdict reports a typed finding: bytes that differ from their
// record, files the database names and the disk lacks, or a member's coded
// refusal of a manifest.
func materialPassVerdict(err error) bool {
	var refusal *MemberRefusalError
	var missing *MissingError
	var receiver *ReceiverStatus
	return errors.As(err, &refusal) || errors.As(err, &missing) || errors.As(err, &receiver) ||
		errors.Is(err, ErrTransferDigestMismatch) || errors.Is(err, ErrMaterialRestartUnpublishedBytes) ||
		errors.Is(err, ErrMaterialRestartPointerChanged) || errors.Is(err, ErrSSHHostKeysMalformed)
}
