//go:build linux && dqlite

package materialmodel

const grantVerdict = CauseCanceled | CauseRefused | CausePhaseChanged

const grantInterrupted = CauseMembershipChanged | CauseNoLeader | CauseBadConn | CauseEOF | CauseUnexpectedEOF |
	CauseObservationTimeout | CauseNetwork

var (
	GrantInterrupted = AnswerPolicy{NoAnswer: grantInterrupted, Verdict: grantVerdict}

	GrantUndecided = AnswerPolicy{NoAnswer: grantInterrupted | CauseFailureResponse, Verdict: grantVerdict}

	ProofUnanswered = AnswerPolicy{
		NoAnswer:     CauseNoLeader,
		NoAnswerLeaf: CauseDeadline | CauseObservationTimeout | CauseBadConn | CauseEOF | CauseUnexpectedEOF,
		Joined:       EveryBranchAlone,
	}

	ProofReadUnanswered = AnswerPolicy{
		NoAnswer: CauseNoLeader | CauseObservationTimeout | CauseInterrupted | CauseWriterBusy | CauseMembershipChanged,
		Verdict:  CauseRefused | CauseNoRow,
	}

	ProofClusterLost = AnswerPolicy{
		NoAnswer:   CauseCanceled | CauseDeadline | CauseBadConn | CauseLostConnection | CauseUnexpectedEOF,
		UnlessFile: CauseLostConnection | CauseUnexpectedEOF,
	}

	ManifestReadUnanswered = AnswerPolicy{
		NoAnswer: CauseCanceled | CauseDeadline | CauseNoLeader | CauseObservationTimeout,
		Verdict:  CauseRefused | CauseNoRow,
		Joined:   EveryBranchAlone,
	}

	ManifestRecheckInterrupted = AnswerPolicy{
		NoAnswer: CauseCanceled | CauseDeadline | CauseNoLeader | CauseObservationTimeout | CauseBadConn |
			CauseEOF | CauseUnexpectedEOF | CauseLostConnection,
		UnlessFile: CauseLostConnection,
		Verdict:    CauseRefused | CauseNoRow,
		Joined:     EveryBranchAlone,
	}

	MaterialIndexUnanswered = AnswerPolicy{
		NoAnswer: CauseCanceled | CauseDeadline | CauseNoLeader | CauseObservationTimeout | CauseBadConn |
			CauseEOF | CauseUnexpectedEOF | CauseLostConnection | CauseWriterBusy | CauseInterrupted,
		UnlessFile: CauseLostConnection,
		Verdict:    CauseRefused | CausePhaseChanged | CauseNoRow,
		Joined:     EveryBranchAlone,
	}

	ReplicationUndecided = AnswerPolicy{
		NoAnswer:     CauseNoLeader | CauseObservationTimeout | CauseBadConn | CauseNoMajority | CauseInterrupted | CauseMembershipChanged | CauseLostConnection,
		NoAnswerLeaf: CauseDeadline,
		UnlessFile:   CauseLostConnection,
		Verdict:      CauseRefused | CauseNoRow | CauseCanceled,
		Joined:       NotJoined,
	}

	StartupClassificationUnanswered = AnswerPolicy{
		NoAnswer: CauseWriterBusy | CauseInterrupted | CauseNoLeader | CauseObservationTimeout | CauseBadConn |
			CauseEOF | CauseUnexpectedEOF | CauseLostConnection,
		UnlessFile: CauseLostConnection,
		Verdict:    CauseCanceled | CauseIdentityConflict,
	}

	PeerUnreachable = AnswerPolicy{
		NoAnswer: CauseNetTimeout | CauseEOF | CauseUnexpectedEOF | CausePeerUnreachable | CauseDeadline,
		Requires: CauseFailedRequest,
		Joined:   EveryBranchAlone,
	}
)
