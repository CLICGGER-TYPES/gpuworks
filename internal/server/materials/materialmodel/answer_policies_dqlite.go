//go:build linux && dqlite

package materialmodel

// The policies the cluster's callers apply, side by side. They are named for
// the question that was asked, not for the caller.

// grantVerdict is what no repeat or wait of a grant may excuse: the caller's
// cancellation and every refusal of this member or of the cluster's state.
const grantVerdict = CauseCanceled | CauseRefused | CausePhaseChanged

// grantInterrupted is what a database leadership change does to a grant
// attempt, and a later attempt can outlive.
const grantInterrupted = CauseMembershipChanged | CauseNoLeader | CauseBadConn | CauseEOF | CauseUnexpectedEOF |
	CauseObservationTimeout | CauseNetwork

var (
	// GrantInterrupted: the database leader could not be reached or changed
	// during the grant. The grant is repeated on it.
	GrantInterrupted = AnswerPolicy{NoAnswer: grantInterrupted, Verdict: grantVerdict}

	// GrantUndecided: the grant carries no verdict on the member. It was
	// interrupted, or the database answered with a failure response, the
	// writer's busy answer among them.
	GrantUndecided = AnswerPolicy{NoAnswer: grantInterrupted | CauseFailureResponse, Verdict: grantVerdict}

	// ProofUnanswered: a failed material proof compared nothing. Its cause
	// is an expired deadline, a database with no leader, a leader not read
	// in time, or a connection lost under the question; of a joined error,
	// every branch is, so a verdict joined to one of these stays a verdict.
	ProofUnanswered = AnswerPolicy{
		NoAnswer:     CauseNoLeader,
		NoAnswerLeaf: CauseDeadline | CauseObservationTimeout | CauseBadConn | CauseEOF | CauseUnexpectedEOF,
		Joined:       EveryBranchAlone,
	}

	// ProofReadUnanswered: a database read the proof could not complete because
	// the database had no leader, changed leader, or was briefly busy or
	// interrupted. A generic database failure response stays a verdict: a
	// refusal raised inside a statement arrives the same way (GWKS-966). Bare
	// EOF stays a finding at every proof stage; lost connections and
	// unexpected EOFs are handled by ProofClusterLost (excluding file errors).
	ProofReadUnanswered = AnswerPolicy{
		NoAnswer: CauseNoLeader | CauseObservationTimeout | CauseInterrupted | CauseWriterBusy | CauseMembershipChanged,
		Verdict:  CauseRefused | CauseNoRow,
	}

	// ProofClusterLost: the proof lost its context, its database connection
	// or the peer it was reading from.
	ProofClusterLost = AnswerPolicy{
		NoAnswer:   CauseCanceled | CauseDeadline | CauseBadConn | CauseLostConnection | CauseUnexpectedEOF,
		UnlessFile: CauseLostConnection | CauseUnexpectedEOF,
	}

	// ManifestReadUnanswered: the first read of the manifest was not answered
	// by the database. It is narrower than a recheck on purpose: this read
	// also opens the member's files, and a missing or unreadable file must
	// stay a verdict.
	ManifestReadUnanswered = AnswerPolicy{
		NoAnswer: CauseCanceled | CauseDeadline | CauseNoLeader | CauseObservationTimeout,
		Verdict:  CauseRefused | CauseNoRow,
		Joined:   EveryBranchAlone,
	}

	// ManifestRecheckInterrupted: a recheck of the manifest failed only
	// because the database or the request went away under it.
	ManifestRecheckInterrupted = AnswerPolicy{
		NoAnswer: CauseCanceled | CauseDeadline | CauseNoLeader | CauseObservationTimeout | CauseBadConn |
			CauseEOF | CauseUnexpectedEOF | CauseLostConnection,
		UnlessFile: CauseLostConnection,
		Verdict:    CauseRefused | CauseNoRow,
		Joined:     EveryBranchAlone,
	}

	// MaterialIndexUnanswered: a receiver's write of the index row for bytes
	// it has just made durable got no answer from the database: no leader,
	// a lost or bad connection, the writer kept busy, an interrupted
	// statement, or the request's own context ending. The receiver reached no
	// verdict on the bytes and says so (ADR 0095 decision 6). A refusal of
	// this member or of the cluster's state, a changed phase and bytes that
	// are missing or differ stay verdicts.
	MaterialIndexUnanswered = AnswerPolicy{
		NoAnswer: CauseCanceled | CauseDeadline | CauseNoLeader | CauseObservationTimeout | CauseBadConn |
			CauseEOF | CauseUnexpectedEOF | CauseLostConnection | CauseWriterBusy | CauseInterrupted,
		UnlessFile: CauseLostConnection,
		Verdict:    CauseRefused | CausePhaseChanged | CauseNoRow,
		Joined:     EveryBranchAlone,
	}

	// ReplicationUndecided: a replication pass that carries no verdict on
	// the member's material. The caller's cancellation, a refusal, and a
	// missing row are not undecided. Transient leader-loss and failover
	// database failures (interrupted statements, lost connections excluding
	// file errors, membership view shifts) stay undecided so a background
	// check during leader failover does not close business admission or
	// cancel an in-flight proof (GWKS-966). Arbitrary SQLITE_BUSY keeps
	// invalidating as the safe default (exact checkpoint contention is
	// matched separately via cluster.RefusedForCheckpoint), and bare
	// EOF/UnexpectedEOF outside a peer request stays a finding (peer-request
	// EOF is matched via PeerUnreachable). A joined error is never undecided
	// here; the caller asks about each branch.
	ReplicationUndecided = AnswerPolicy{
		NoAnswer:     CauseNoLeader | CauseObservationTimeout | CauseBadConn | CauseNoMajority | CauseInterrupted | CauseMembershipChanged | CauseLostConnection,
		NoAnswerLeaf: CauseDeadline,
		UnlessFile:   CauseLostConnection,
		Verdict:      CauseRefused | CauseNoRow | CauseCanceled,
		Joined:       NotJoined,
	}

	// StartupClassificationUnanswered: a member's startup classification
	// read nothing it could judge the member by. The database answered busy
	// (its writer stayed taken, or SQLite was recovering its WAL index) or
	// interrupted the statement, which is what a member recovering or members
	// starting staggered give; or it had no leader, or the connection went
	// away. The caller begins the read again. Its own cancellation and an
	// identity that is not the database's stay verdicts; a corrupt database,
	// a schema mismatch and anything unknown carry none of these causes and
	// stay findings. A join is not split (AnyCause): one of these causes
	// anywhere in it is enough, unless a verdict is also there. Only reads
	// are repeated on it: an interrupted or lost COMMIT is never replayed.
	StartupClassificationUnanswered = AnswerPolicy{
		NoAnswer: CauseWriterBusy | CauseInterrupted | CauseNoLeader | CauseObservationTimeout | CauseBadConn |
			CauseEOF | CauseUnexpectedEOF | CauseLostConnection,
		UnlessFile: CauseLostConnection,
		Verdict:    CauseCanceled | CauseIdentityConflict,
	}

	// PeerUnreachable: a request to another member that itself failed and
	// delivered no answer. A failed certificate or identity check is not
	// among these, and neither is the same network error outside a request.
	PeerUnreachable = AnswerPolicy{
		NoAnswer: CauseNetTimeout | CauseEOF | CauseUnexpectedEOF | CausePeerUnreachable | CauseDeadline,
		Requires: CauseFailedRequest,
		Joined:   EveryBranchAlone,
	}
)
