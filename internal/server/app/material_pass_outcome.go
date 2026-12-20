//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialPassOutcome is what a failed replication pass, probe or check
// amounts to for the member that ran it (ADR 0095). It is a closed set: every
// error reaching the decision is one of these, and each one either leaves
// the member serving on its proof while the next pass repeats the work, or
// closes it. A failure nothing classifies is unclassified: it still closes,
// the safe default, and its id says that nobody decided it.
type materialPassOutcome string

const (
	// Pending: the next pass repeats the work; the member keeps serving on
	// its proof, which still runs out on its own.
	passPendingUnpublished       materialPassOutcome = "pending_unpublished"        // the publication is of an earlier manifest version (ADR 0148 decision 2)
	passPendingMember            materialPassOutcome = "pending_member"             // a skipped member has not received the manifest yet (decision 7)
	passPendingPeersUnbound      materialPassOutcome = "pending_peers_unbound"      // other configured members are not yet bound to admissions (ADR 0137 decision 21)
	passPendingCheckpoint        materialPassOutcome = "pending_checkpoint"         // the database was checkpointing
	passPendingUnreachable       materialPassOutcome = "pending_unreachable"        // a member did not answer, or has no HTTPS origin yet
	passPendingUndecided         materialPassOutcome = "pending_undecided"          // no leader, too few answers, a commit of unknown outcome, or a manifest of another version
	passPendingMembershipChanged materialPassOutcome = "pending_membership_changed" // the member list changed around this member (decision 16)
	passPendingRewritten         materialPassOutcome = "pending_rewritten"          // a file of this member changed while the pass read it (ADR 0148 decision 3)
	passPendingMaintenance       materialPassOutcome = "pending_maintenance"        // the cluster maintenance phase left serving or changed under the check (decision 16)

	// Closing.
	passMemberAbsent materialPassOutcome = "member_absent" // this member is gone from the member list
	passCanceled     materialPassOutcome = "canceled"      // the caller ended the pass
	passVerdict      materialPassOutcome = "verdict"       // a typed finding about the bytes or a member's refusal
	passUnclassified materialPassOutcome = "unclassified"  // nothing classifies the failure
)

// materialPassOutcomes is every outcome, in the order above.
var materialPassOutcomes = []materialPassOutcome{
	passPendingUnpublished, passPendingMember, passPendingPeersUnbound, passPendingCheckpoint, passPendingUnreachable, passPendingUndecided, passPendingMembershipChanged,
	passPendingRewritten, passPendingMaintenance,
	passMemberAbsent, passCanceled, passVerdict, passUnclassified,
}

// closes reports whether the outcome closes the member's business admission.
// An outcome outside the set closes.
func (o materialPassOutcome) closes() bool {
	switch o {
	case passPendingUnpublished, passPendingMember, passPendingPeersUnbound, passPendingCheckpoint, passPendingUnreachable, passPendingUndecided, passPendingMembershipChanged,
		passPendingRewritten, passPendingMaintenance:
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
func (o materialPassOutcome) verdict() bool {
	return o == passVerdict || o == passMemberAbsent
}

// materialPassOutcomeOf classifies the failure err of a pass, a probe or a
// check. nil is no failure and has no outcome. A joined failure is pending
// only when every branch on its own is: a second cause may describe changed
// bytes or an uncertain commit, and an unavailable peer must not hide it.
// Among closing branches, a positive verdict takes precedence over an
// unclassified or canceled branch so it cannot be masked (GWKS-763).
func materialPassOutcomeOf(err error) materialPassOutcome {
	if err == nil {
		return ""
	}
	if branches, joined := store.JoinedBranches(err); joined {
		if len(branches) == 0 || slices.Contains(branches, nil) {
			return passUnclassified
		}
		outcomes := make([]materialPassOutcome, len(branches))
		for i, branch := range branches {
			outcomes[i] = materialPassOutcomeOf(branch)
		}
		if i := slices.IndexFunc(outcomes, materialPassOutcome.verdict); i >= 0 {
			return outcomes[i]
		}
		if i := slices.IndexFunc(outcomes, materialPassOutcome.closes); i >= 0 {
			return outcomes[i]
		}
		return outcomes[0]
	}
	var pending *materialMemberPending
	var peersUnbound *store.MaterialPeersUnboundError
	var changed *materialMembershipChanged
	var noOrigin *materialMemberWithoutOrigin
	var rewritten *materialLocalDigestMismatch
	switch {
	case errors.Is(err, errMaterialInventoryUnpublished), errors.Is(err, errMaterialRestartAlone), errors.Is(err, errMaterialSSHHostKeysTOFUAppend):
		// Nothing to compare: an earlier version's publication, no peer, or a
		// pure TOFU append on ssh-hostkeys.json awaiting republication (ADR 0148 decision 1).
		return passPendingUnpublished
	case errors.As(err, &pending):
		return passPendingMember
	case errors.As(err, &peersUnbound):
		return passPendingPeersUnbound
	case materialCheckpointContention(err):
		return passPendingCheckpoint
	case peerUnreachable(err), errors.As(err, &noOrigin):
		return passPendingUnreachable
	case store.ReplicationUndecided.Unanswered(err), errors.Is(err, errMaterialManifestVersion), materialDigestNoVerdict(err), errors.Is(err, errMaterialPeerUnanswered):
		// A manifest of another version, a digest-cache check that reached
		// no verdict (stale, changed, pending, closed), or an authenticated
		// peer 404 (holds_no_copy or serves_no_route) is no answer
		// (ADR 0148 decision 2, ADR 0109 decision 10, ADR 0137 decision 7).
		return passPendingUndecided
	case errors.As(err, &changed):
		if changed.selfAbsent {
			return passMemberAbsent
		}
		return passPendingMembershipChanged
	case errors.Is(err, store.ErrMaintenanceNotServing), errors.Is(err, store.ErrMaintenancePhaseChanged):
		// Cluster maintenance is cluster state, not a verdict on this member's
		// trust roots (ADR 0095 decision 16, ADR 0148 decision 3).
		return passPendingMaintenance
	case errors.Is(err, context.Canceled):
		return passCanceled
	case errors.As(err, &rewritten), errors.Is(err, errMaterialOwnRewritten):
		// Checked before the verdicts: the mismatch wraps the digest
		// refusal, which is a verdict about bytes received from a peer.
		return passPendingRewritten
	case materialPassVerdict(err):
		return passVerdict
	}
	return passUnclassified
}

// materialPassVerdict reports a typed finding: bytes that differ from their
// record, files the database names and the disk lacks, or a member's coded
// refusal of a manifest.
func materialPassVerdict(err error) bool {
	var refusal *materialMemberRefusal
	var missing *materialsMissingError
	var receiver *materialReceiverStatus
	return errors.As(err, &refusal) || errors.As(err, &missing) || errors.As(err, &receiver) ||
		errors.Is(err, errMaterialTransferDigestMismatch) || errors.Is(err, errMaterialRestartUnpublishedBytes) ||
		errors.Is(err, errMaterialRestartPointerChanged) || errors.Is(err, errMaterialSSHHostKeysMalformed)
}
