//go:build linux && dqlite

package store

import (
	"database/sql"
	"errors"
	"net"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// sqliteInterrupt is SQLite's primary result code SQLITE_INTERRUPT.
const sqliteInterrupt = 9

// AnswerCause is a set of causes an error can carry.
type AnswerCause = materialmodel.AnswerCause

const (
	CauseAdmissionRejected     = materialmodel.CauseAdmissionRejected
	CauseIdentityConflict      = materialmodel.CauseIdentityConflict
	CauseMaintenanceNotServing = materialmodel.CauseMaintenanceNotServing
	CauseBusinessWritesClosed  = materialmodel.CauseBusinessWritesClosed
	CausePhaseChanged          = materialmodel.CausePhaseChanged
	CauseNoRow                 = materialmodel.CauseNoRow
	CauseCanceled              = materialmodel.CauseCanceled
	CauseDeadline              = materialmodel.CauseDeadline
	CauseNoLeader              = materialmodel.CauseNoLeader
	CauseObservationTimeout    = materialmodel.CauseObservationTimeout
	CauseBadConn               = materialmodel.CauseBadConn
	CauseEOF                   = materialmodel.CauseEOF
	CauseUnexpectedEOF         = materialmodel.CauseUnexpectedEOF
	CauseMembershipChanged     = materialmodel.CauseMembershipChanged
	CauseNetwork               = materialmodel.CauseNetwork
	CauseNetTimeout            = materialmodel.CauseNetTimeout
	CausePeerUnreachable       = materialmodel.CausePeerUnreachable
	CauseBrokenPipe            = materialmodel.CauseBrokenPipe
	CauseIODeadline            = materialmodel.CauseIODeadline
	CauseWriterBusy            = materialmodel.CauseWriterBusy
	CauseInterrupted           = materialmodel.CauseInterrupted
	CauseFailureResponse       = materialmodel.CauseFailureResponse
	CauseNoMajority            = materialmodel.CauseNoMajority
	CauseFile                  = materialmodel.CauseFile
	CauseFailedRequest         = materialmodel.CauseFailedRequest
	CauseMemberRefused         = materialmodel.CauseMemberRefused
	CauseClusterNotServing     = materialmodel.CauseClusterNotServing
	CauseRefused               = materialmodel.CauseRefused
	CauseLostConnection        = materialmodel.CauseLostConnection
)

// JoinRule is how a policy reads an error with several causes.
type JoinRule = materialmodel.JoinRule

const (
	AnyCause         = materialmodel.AnyCause
	EveryBranchAlone = materialmodel.EveryBranchAlone
	NotJoined        = materialmodel.NotJoined
)

// AnswerPolicy is what one caller takes for no answer.
type AnswerPolicy = materialmodel.AnswerPolicy

// RefusesMember reports whether err is the database's verdict against key.
func RefusesMember(err error, key string) bool { return materialmodel.RefusesMember(err, key) }

// Causes reports which of the causes in among err carries anywhere in it.
func Causes(err error, among AnswerCause) AnswerCause { return materialmodel.Causes(err, among) }

// JoinedBranches finds the first multi-cause error along err's wrapper chain.
func JoinedBranches(err error) ([]error, bool) { return materialmodel.JoinedBranches(err) }

// EveryBranch reports whether err is a non-empty join where each branch holds.
func EveryBranch(err error, holds func(error) bool) (held, joined bool) {
	return materialmodel.EveryBranch(err, holds)
}

// What a member answers for a statement the replicated database did not
// take (ADR 0147 decision 3 A): the one place that turns a database error
// into a cluster code. The replicated pools ask with the phase the statement
// failed in, the business write entries with what their transaction
// returned. An error already answered is returned as it is.
func clusterAnswer(phase statementPhase, err error) error {
	if err == nil || alreadyAnswered(err) {
		return err
	}
	var product *messages.ProductError
	switch {
	case errors.As(err, &product) && product.Code() == messages.ErrorClusterDatabaseBusy:
		return messages.Retryable(messages.ErrorClusterDatabaseBusy, databaseBusyRetry, product.Params(),
			"the cluster database is busy; nothing was written, try again").Wrapping(err)
	case errors.As(err, &product) && product.Code() == messages.ErrorClusterDatabaseCheckpointBusy:
		return messages.Persistent(product.Code(), product.Params(), product.Error()).Wrapping(err)
	case errors.Is(err, ErrBusinessWritesClosed):
		return messages.Retryable(messages.ErrorClusterMemberNotReady, memberNotReadyRetry, nil,
			"this control-plane member is not serving business writes right now; nothing was written").
			Because(refusalBusinessWritesClosed).Wrapping(err)
	case errors.Is(err, ErrStaleSchedulingGeneration):
		return leaderChanging(err)
	case Causes(err, CauseNoLeader) != 0 || errors.Is(err, cluster.ErrStopNotSent):
		return leaderChanging(err)
	case errors.Is(err, ErrStopWriteOutcomeUnknown):
		return writeOutcomeUnknown(err)
	case !lostLeader(err):
		return err
	case phase == phaseCommit:
		return writeOutcomeUnknown(err)
	}
	return leaderChanging(err)
}

const (
	leaderChangingRetry = time.Second
	memberNotReadyRetry = 2 * time.Second
	databaseBusyRetry   = 2 * time.Second
)

const refusalBusinessWritesClosed = "business_writes_closed"

func writeOutcomeUnknown(err error) error {
	return messages.WrapProductError(messages.ErrorClusterWriteOutcomeUnknown,
		"the write was sent to the cluster database and its answer was lost, so it may have taken effect; read the result back before doing it again",
		nil, err)
}

func leaderChanging(err error) error {
	return messages.Retryable(messages.ErrorClusterLeaderChanging, leaderChangingRetry, nil,
		"the cluster database is changing its leader; nothing was written, try again").Wrapping(err)
}

func lostLeader(err error) bool {
	return Causes(err, CauseBadConn|CauseEOF|CauseUnexpectedEOF|CausePeerUnreachable|CauseBrokenPipe|CauseInterrupted) != 0 ||
		errors.Is(err, sql.ErrConnDone) || errors.Is(err, net.ErrClosed)
}

func alreadyAnswered(err error) bool {
	var refusal *messages.Refusal
	if errors.As(err, &refusal) {
		return true
	}
	var product *messages.ProductError
	return errors.As(err, &product) && product.Code() == messages.ErrorClusterWriteOutcomeUnknown
}
