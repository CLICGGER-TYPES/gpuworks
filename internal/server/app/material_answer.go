//go:build linux && dqlite

package app

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The two questions whose "no answer" includes causes only this package
// knows: the store's policy, and the cause added to it.

// proofClusterLostPolicy: the proof lost its context, its database
// connection, the peer it was reading from, or the majority it needs.
var proofClusterLostPolicy = store.ProofClusterLost.Also(func(err error) bool {
	return errors.Is(err, errCandidateMaterialNoMajority) || errors.Is(err, errRemoteMaterialBatchUnavailable)
})

// proofDatabaseContentionPolicy: transient database writer contention,
// statement interruption, or membership change observed during a proof without
// any refusal, file error, or missing-row finding. Treating these as
// unanswered keeps post-migration reopening holds and proof grace windows from
// collapsing on startup write contention (GWKS-763). Bare io.EOF stays a
// finding at every proof stage; unexpected EOFs and lost connections are
// handled by ProofClusterLost (excluding file errors).
var proofDatabaseContentionPolicy = store.AnswerPolicy{
	NoAnswer: store.CauseWriterBusy | store.CauseInterrupted | store.CauseMembershipChanged,
	Verdict:  store.CauseRefused | store.CausePhaseChanged | store.CauseNoRow | store.CauseFile,
	Joined:   store.EveryBranchAlone,
}

// manifestReadTransientPolicy: transient database busy or interrupt responses
// while a manifest receiver reads its rows, with no refusal or file finding.
var manifestReadTransientPolicy = store.AnswerPolicy{
	NoAnswer: store.CauseWriterBusy | store.CauseInterrupted,
	Verdict:  store.CauseRefused | store.CausePhaseChanged | store.CauseNoRow | store.CauseFile,
	Joined:   store.EveryBranchAlone,
}

// peerUnreachablePolicy: a peer contributed no material copy because it
// could not be reached, by the request's own failure or by what its answer
// said: a receiver whose database port timed out, or one that refused
// before it inspected anything. An authenticated response with missing,
// changed or misidentified bytes is a proof failure, never an unreachable
// peer.
var peerUnreachablePolicy = store.PeerUnreachable.Also(func(err error) bool {
	var partitioned *memberDatabasePartitioned
	var refusal *materialReceiverStatus
	return errors.As(err, &partitioned) || (errors.As(err, &refusal) && refusal.unauthorized)
})

func proofClusterLost(err error) bool { return proofClusterLostPolicy.Unanswered(err) }

func proofDatabaseUnanswered(err error) bool {
	return cluster.RefusedForCheckpoint(err) || proofDatabaseContentionPolicy.Unanswered(err)
}

func manifestReadTransientUnanswered(err error) bool {
	return cluster.RefusedForCheckpoint(err) || manifestReadTransientPolicy.Unanswered(err)
}

func peerUnreachable(err error) bool { return peerUnreachablePolicy.Unanswered(err) }
