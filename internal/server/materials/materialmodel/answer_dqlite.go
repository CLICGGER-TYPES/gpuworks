//go:build linux && dqlite

package materialmodel

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"io/fs"
	"math/bits"
	"net"
	"net/url"
	"os"
	"syscall"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"gorm.io/gorm"
)

// sqliteInterrupt is SQLite's primary result code SQLITE_INTERRUPT, which
// go-dqlite does not name.
const sqliteInterrupt = 9

// AnswerCause is a set of causes an error can carry.
type AnswerCause uint32

const (
	CauseAdmissionRejected AnswerCause = 1 << iota
	CauseIdentityConflict
	CauseMaintenanceNotServing
	CauseBusinessWritesClosed
	CausePhaseChanged
	CauseNoRow
	CauseCanceled
	CauseDeadline
	CauseNoLeader
	CauseObservationTimeout
	CauseBadConn
	CauseEOF
	CauseUnexpectedEOF
	CauseMembershipChanged
	CauseNetwork
	CauseNetTimeout
	CausePeerUnreachable
	CauseBrokenPipe
	CauseIODeadline
	CauseWriterBusy
	CauseInterrupted
	CauseFailureResponse
	CauseNoMajority
	CauseFile
	CauseFailedRequest
)

const (
	CauseMemberRefused     = CauseAdmissionRejected | CauseIdentityConflict
	CauseClusterNotServing = CauseMaintenanceNotServing | CauseBusinessWritesClosed
	CauseRefused           = CauseMemberRefused | CauseClusterNotServing
	CauseLostConnection    = CauseNetTimeout | CausePeerUnreachable | CauseBrokenPipe | CauseIODeadline
)

// RefusesMember reports whether err is the database's verdict against the
// member with this key.
func RefusesMember(err error, key string) bool {
	if key == "" {
		return false
	}
	if Causes(err, CauseIdentityConflict) != 0 {
		return true
	}
	var refusal *ClusterAdmissionRefusal
	return errors.As(err, &refusal) && refusal.Key == key
}

// Causes reports which of the causes in among err carries anywhere in it,
// wrapped or joined.
func Causes(err error, among AnswerCause) AnswerCause {
	if err == nil {
		return 0
	}
	var found AnswerCause
	if among&(CauseNetwork|CauseNetTimeout) != 0 {
		found |= network(err) & among
	}
	for rest := among &^ (CauseNetwork | CauseNetTimeout); rest != 0; rest &= rest - 1 {
		if cause := AnswerCause(1) << bits.TrailingZeros32(uint32(rest)); carriesOne(err, cause) {
			found |= cause
		}
	}
	return found
}

func carriesOne(err error, cause AnswerCause) bool {
	switch cause {
	case CauseAdmissionRejected:
		return errors.Is(err, ErrClusterAdmissionRejected)
	case CauseIdentityConflict:
		return errors.Is(err, ErrClusterIdentityConflict)
	case CauseMaintenanceNotServing:
		return errors.Is(err, ErrMaintenanceNotServing)
	case CauseBusinessWritesClosed:
		return errors.Is(err, ErrBusinessWritesClosed)
	case CausePhaseChanged:
		return errors.Is(err, ErrMaintenancePhaseChanged)
	case CauseNoRow:
		return errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, ErrNotFound)
	case CauseCanceled:
		return errors.Is(err, context.Canceled)
	case CauseDeadline:
		return errors.Is(err, context.DeadlineExceeded)
	case CauseNoLeader:
		return errors.Is(err, dqlitedriver.ErrNoAvailableLeader)
	case CauseObservationTimeout:
		return errors.Is(err, ErrClusterMembershipObservationTimeout)
	case CauseBadConn:
		return errors.Is(err, driver.ErrBadConn)
	case CauseEOF:
		return errors.Is(err, io.EOF)
	case CauseUnexpectedEOF:
		return errors.Is(err, io.ErrUnexpectedEOF)
	case CauseMembershipChanged:
		return errors.Is(err, ErrClusterMembershipChanged)
	case CausePeerUnreachable:
		return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
			errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
	case CauseBrokenPipe:
		return errors.Is(err, syscall.EPIPE)
	case CauseIODeadline:
		return errors.Is(err, os.ErrDeadlineExceeded)
	case CauseWriterBusy:
		var failure dqlitedriver.Error
		return errors.As(err, &failure) && failure.Code&0xff == dqlitedriver.ErrBusy
	case CauseInterrupted:
		var failure dqlitedriver.Error
		return errors.As(err, &failure) && failure.Code&0xff == sqliteInterrupt
	case CauseFailureResponse:
		var failure dqlitedriver.Error
		return errors.As(err, &failure)
	case CauseNoMajority:
		return errors.Is(err, ErrMaterialManifestNoMajority)
	case CauseFile:
		var file *fs.PathError
		return errors.As(err, &file)
	case CauseFailedRequest:
		var request *url.Error
		return errors.As(err, &request)
	}
	return false
}

func network(err error) AnswerCause {
	var first net.Error
	if !errors.As(err, &first) {
		return 0
	}
	var found AnswerCause
	if _, bare := first.(syscall.Errno); !bare {
		found |= CauseNetwork
	}
	if first.Timeout() {
		found |= CauseNetTimeout
	}
	return found
}

func leafCause(err error) AnswerCause {
	for err != nil {
		wrapped, ok := err.(interface{ Unwrap() error })
		if !ok {
			break
		}
		err = wrapped.Unwrap()
	}
	switch err {
	case context.DeadlineExceeded:
		return CauseDeadline
	case ErrClusterMembershipObservationTimeout:
		return CauseObservationTimeout
	case driver.ErrBadConn:
		return CauseBadConn
	case io.EOF:
		return CauseEOF
	case io.ErrUnexpectedEOF:
		return CauseUnexpectedEOF
	}
	return 0
}

// JoinedBranches finds the first multi-cause error along err's single-wrapper chain.
func JoinedBranches(err error) ([]error, bool) {
	for cause := err; cause != nil; {
		if joined, multiple := cause.(interface{ Unwrap() []error }); multiple {
			return joined.Unwrap(), true
		}
		wrapped, ok := cause.(interface{ Unwrap() error })
		if !ok {
			return nil, false
		}
		cause = wrapped.Unwrap()
	}
	return nil, false
}

// EveryBranch reports whether err is a join, found along its single-wrapper
// chain, and if so whether it is non-empty and each branch satisfies holds.
func EveryBranch(err error, holds func(error) bool) (held, joined bool) {
	branches, joined := JoinedBranches(err)
	if !joined {
		return false, false
	}
	for _, branch := range branches {
		if branch == nil || !holds(branch) {
			return false, true
		}
	}
	return len(branches) > 0, true
}

// JoinRule is how a policy reads an error with several causes.
type JoinRule uint8

const (
	AnyCause JoinRule = iota
	EveryBranchAlone
	NotJoined
)

// AnswerPolicy is what one caller takes for no answer.
type AnswerPolicy struct {
	NoAnswer     AnswerCause
	NoAnswerLeaf AnswerCause
	UnlessFile   AnswerCause
	Requires     AnswerCause
	Verdict      AnswerCause
	Joined       JoinRule
	also         func(error) bool
}

// Also returns a copy of the policy that takes one more cause for no answer.
func (p AnswerPolicy) Also(recognises func(error) bool) AnswerPolicy {
	p.also = recognises
	return p
}

// Unanswered reports whether err is no answer under the policy.
func (p AnswerPolicy) Unanswered(err error) bool {
	if err == nil {
		return false
	}
	switch p.Joined {
	case EveryBranchAlone:
		if held, joined := EveryBranch(err, p.Unanswered); joined {
			return held
		}
	case NotJoined:
		if _, joined := JoinedBranches(err); joined {
			return false
		}
	}
	if p.Verdict != 0 && Causes(err, p.Verdict) != 0 {
		return false
	}
	return p.accepted(err)
}

func (p AnswerPolicy) accepted(err error) bool {
	if p.also != nil && p.also(err) {
		return true
	}
	if p.Requires != 0 && Causes(err, p.Requires) != p.Requires {
		return false
	}
	accept := p.NoAnswer
	if p.UnlessFile != 0 && Causes(err, CauseFile) != 0 {
		accept &^= p.UnlessFile
	}
	return (accept != 0 && Causes(err, accept) != 0) || leafCause(err)&p.NoAnswerLeaf != 0
}

// ReplicatedReadInterrupted reports a dqlite server failure response that
// interrupted a read.
func ReplicatedReadInterrupted(err error) bool {
	return Causes(err, CauseFailureResponse) != 0
}

// ReplicatedLeaderUnavailable reports a dial that found no elected leader.
func ReplicatedLeaderUnavailable(err error) bool {
	return Causes(err, CauseNoLeader) != 0
}

// ReplicatedWriterBusy reports a dqlite failure whose primary code is SQLITE_BUSY.
func ReplicatedWriterBusy(err error) bool {
	return Causes(err, CauseWriterBusy) != 0
}

// ClosedMemberErrorClass classifies low-level cluster errors into safe
// diagnostic labels without exposing paths or credentials.
func ClosedMemberErrorClass(err error) string {
	var timeout net.Error
	refused := Causes(err, CauseRefused)
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, driver.ErrBadConn):
		return "bad_connection"
	case refused&CauseAdmissionRejected != 0:
		return "admission_rejected"
	case refused&CauseIdentityConflict != 0:
		return "identity_conflict"
	case refused&CauseMaintenanceNotServing != 0:
		return "maintenance_not_serving"
	case refused&CauseBusinessWritesClosed != 0:
		return "business_writes_closed"
	case ReplicatedLeaderUnavailable(err):
		return "no_leader"
	case errors.Is(err, ErrClusterMembershipObservationTimeout):
		return "observation_timeout"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection_closed"
	case errors.As(err, &timeout):
		return "network"
	case ReplicatedReadInterrupted(err):
		return "interrupted_response"
	default:
		return "other"
	}
}
