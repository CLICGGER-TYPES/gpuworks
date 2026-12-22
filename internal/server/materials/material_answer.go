//go:build linux && dqlite

package materials

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// The two questions whose "no answer" includes causes only this package
// knows: the store's policy, and the cause added to it.

// proofClusterLostPolicy: the proof lost its context, its database
// connection, the peer it was reading from, or the majority it needs.
var proofClusterLostPolicy = materialmodel.ProofClusterLost.Also(func(err error) bool {
	return errors.Is(err, ErrCandidateMaterialNoMajority) || errors.Is(err, ErrRemoteBatchUnavailable)
})

// proofDatabaseContentionPolicy: transient database writer contention,
// statement interruption, or membership change observed during a proof without
// any refusal, file error, or missing-row finding. Treating these as
// unanswered keeps post-migration reopening holds and proof grace windows from
// collapsing on startup write contention (GWKS-763). Bare io.EOF stays a
// finding at every proof stage; unexpected EOFs and lost connections are
// handled by ProofClusterLost (excluding file errors).
var proofDatabaseContentionPolicy = materialmodel.AnswerPolicy{
	NoAnswer: materialmodel.CauseWriterBusy | materialmodel.CauseInterrupted | materialmodel.CauseMembershipChanged,
	Verdict:  materialmodel.CauseRefused | materialmodel.CausePhaseChanged | materialmodel.CauseNoRow | materialmodel.CauseFile,
	Joined:   materialmodel.EveryBranchAlone,
}

// manifestReadTransientPolicy: transient database busy or interrupt responses
// while a manifest receiver reads its rows, with no refusal or file finding.
var manifestReadTransientPolicy = materialmodel.AnswerPolicy{
	NoAnswer: materialmodel.CauseWriterBusy | materialmodel.CauseInterrupted,
	Verdict:  materialmodel.CauseRefused | materialmodel.CausePhaseChanged | materialmodel.CauseNoRow | materialmodel.CauseFile,
	Joined:   materialmodel.EveryBranchAlone,
}

// peerUnreachablePolicy: a peer contributed no material copy because it
// could not be reached, by the request's own failure or by what its answer
// said: a receiver whose database port timed out, or one that refused
// before it inspected anything. An authenticated response with missing,
// changed or misidentified bytes is a proof failure, never an unreachable
// peer.
var peerUnreachablePolicy = materialmodel.PeerUnreachable.Also(func(err error) bool {
	var partitioned *memberDatabasePartitioned
	var refusal *ReceiverStatus
	return errors.As(err, &partitioned) || (errors.As(err, &refusal) && refusal.unauthorized)
})

func ProofClusterLost(err error) bool { return proofClusterLostPolicy.Unanswered(err) }

func ProofDatabaseUnanswered(err error) bool {
	return cluster.RefusedForCheckpoint(err) || proofDatabaseContentionPolicy.Unanswered(err)
}

func manifestReadTransientUnanswered(err error) bool {
	return cluster.RefusedForCheckpoint(err) || manifestReadTransientPolicy.Unanswered(err)
}

func PeerUnreachable(err error) bool { return peerUnreachablePolicy.Unanswered(err) }
