package app

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ClusterObservation is what one member sees of its control-plane cluster at
// one moment: who the members are, which answer, and whether the cluster can
// lose another. It carries the facts and verdicts of the status report
// (`cluster-status`) as values a module can serve; the report's own lines are
// worded from the same verdicts, so the two cannot disagree.
//
// Clustered is false for a single server and for a build without the cluster
// runtime; every other field is then zero except ObservedAt.
type ClusterObservation struct {
	Clustered  bool
	ObservedAt time.Time
	// ProbeTimeout is the deadline each probe of this observation had.
	ProbeTimeout time.Duration
	// LeaderID is the database leader the members reported, zero when none
	// was observed.
	LeaderID uint64
	// Voters counts the voters in the membership this observation used.
	Voters int
	// FaultTolerance says whether the cluster still serves after one more
	// member fails.
	FaultTolerance ClusterFaultTolerance
	// Forming is true while the cluster's newest admission may still be on
	// its way into the membership, or an installation may still be starting
	// its members. A forming cluster is not reported as short of anything.
	Forming bool
	// Shortfall says why a cluster whose business answers is not at full
	// strength; its Kind is ClusterShortfallNone when it is, or when that
	// cannot be told.
	Shortfall ClusterShortfall
	Members   []ClusterObservedMember
	// StorageStalls is the cluster's suggestion from the members' storage
	// stall warnings, nil while no member warns
	// (docs/adr/0125-storage-stalls-against-the-election-timeout.md).
	StorageStalls *ClusterStallsAdvice
}

// ClusterFaultTolerance is the verdict of the report's "Fault tolerant" line.
type ClusterFaultTolerance string

const (
	// ClusterTolerant: the cluster keeps a majority after losing one more voter.
	ClusterTolerant ClusterFaultTolerance = "tolerant"
	// ClusterNotTolerant: losing one more voter stops the cluster.
	ClusterNotTolerant ClusterFaultTolerance = "not_tolerant"
	// ClusterToleranceUnverified: a voter gave no answer in time, so the
	// question is open.
	ClusterToleranceUnverified ClusterFaultTolerance = "unverified"
)

// ClusterShortfallKind names what a cluster lacks.
type ClusterShortfallKind string

const (
	ClusterShortfallNone ClusterShortfallKind = ""
	// ClusterShortfallFewVoters: fewer than three voters among the members.
	ClusterShortfallFewVoters ClusterShortfallKind = "few_voters"
	// ClusterShortfallVotersMissing: three voters or more, and some are
	// unreachable or gave no answer in time.
	ClusterShortfallVotersMissing ClusterShortfallKind = "voters_missing"
)

// ClusterShortfall is the reason behind a degraded verdict. Voters and
// Members are set for every kind but none; Unreachable, RouteDown, and Silent
// count the voters that refused a connection (or whose host is unreachable),
// the voters whose member route to the leader is judged down, and the ones
// that gave no answer within the probe timeout.
type ClusterShortfall struct {
	Kind        ClusterShortfallKind
	Voters      int
	Members     int
	Unreachable int
	RouteDown   int
	Silent      int
}

// ClusterObservedMember is one member of the observed membership.
type ClusterObservedMember struct {
	ID      uint64
	Address string
	// Self marks the member that took the observation.
	Self bool
	// Role is the raft role: "voter", "stand-by" or "spare".
	Role string
	// Live is true when the role came from the leader's membership and false
	// when only this member's cached membership file names the member.
	Live bool
	// Database is what the member's database port did when this member
	// connected: "open", "connection refused", "timed out", "unreachable",
	// or "not observed".
	Database string
	// Listener is what the member's enrollment listener did: "reached
	// process", "refused", "timed out", "unreachable" or "not observed". For
	// Self it reports the local listener the same way.
	Listener string
	// StorageStalls is what the member answered the storage stall question;
	// Stalls is its warning when the answer is ClusterStallsWarning.
	StorageStalls ClusterStallsState
	Stalls        *ClusterMemberStalls
	// StorageHeadroom is this member's data directory headroom and
	// member_storage_headroom diagnostics check (ADR 0109 decision 7).
	StorageHeadroom *ClusterMemberStorageHeadroom `json:"storage_headroom,omitempty"`
	// Materials is this member's visible data-tier material gaps and
	// unstable trust-root files (ADR 0148 decisions 3 and 6); nil while
	// none exist or unknown. It does not affect readiness or fault tolerance.
	Materials *ClusterMemberMaterials `json:"materials,omitempty"`
	// RaftProgress is the member's own Raft progress as its database node
	// answered it (docs/adr/0109-member-serving-state.md decision 16); nil
	// when the member was not asked or gave no answer, and
	// RaftProgressUnknown then says why. It is never a zero standing in for
	// an unknown.
	RaftProgress        *ClusterRaftProgress
	RaftProgressUnknown *ClusterRaftProgressUnknown
}

// ClusterRaftProgress is what one member's database node answered about its
// own Raft progress, and when the answer arrived on the observing member's
// clock. Commit is the highest entry the node knows to be committed, Stored
// the last entry on its own disk (0 while it installs a snapshot from the
// leader) and Applied the last entry applied to its state machine; Leader is
// the leader the node knows, 0 for none (a leader handing over leadership
// knows none). A member has caught up with a confirmed write once its
// Applied reaches the leader's commit index read after that write.
type ClusterRaftProgress struct {
	ObservedAt              time.Time
	State                   ClusterRaftState
	Term, Leader            uint64
	Commit, Stored, Applied uint64
}

// ClusterRaftState is the Raft state a member's node answered with.
type ClusterRaftState string

const (
	ClusterRaftUnavailable ClusterRaftState = "unavailable"
	ClusterRaftFollower    ClusterRaftState = "follower"
	ClusterRaftCandidate   ClusterRaftState = "candidate"
	ClusterRaftLeader      ClusterRaftState = "leader"
)

// ClusterRaftProgressUnknown says why a member's Raft progress is not known.
// NodeCode is set for ClusterProgressRefused and Within for
// ClusterProgressTimeout.
type ClusterRaftProgressUnknown struct {
	Reason   ClusterProgressReason
	NodeCode uint64
	Within   time.Duration
}

// ClusterProgressReason is why a member's Raft progress is not known.
type ClusterProgressReason string

const (
	// ClusterProgressNotAsked: the member's database port was not open
	// (its Database says what it did), or it has no database address.
	ClusterProgressNotAsked ClusterProgressReason = "not_asked"
	// ClusterProgressNoTransport: this member has no usable member
	// certificate or transport policy to ask with, so nobody was asked.
	ClusterProgressNoTransport ClusterProgressReason = "no_transport"
	// ClusterProgressTimeout: no answer within the question's deadline.
	ClusterProgressTimeout ClusterProgressReason = "timeout"
	// ClusterProgressNoAnswer: the connection failed or was dropped.
	ClusterProgressNoAnswer ClusterProgressReason = "no_answer"
	// ClusterProgressRefused: the node answered with a failure, as a
	// database process that predates the question does.
	ClusterProgressRefused ClusterProgressReason = "refused"
	// ClusterProgressUnusable: the answer was another node's, or its values
	// cannot be a node's own.
	ClusterProgressUnusable ClusterProgressReason = "unusable"
)

// ClusterStallsState is a member's answer to the storage stall question.
type ClusterStallsState string

const (
	// ClusterStallsNone: the member answered and gives no warning.
	ClusterStallsNone ClusterStallsState = "none"
	// ClusterStallsWarning: the member's warning stands.
	ClusterStallsWarning ClusterStallsState = "warning"
	// ClusterStallsUnknown: the member was not asked, gave no answer, or its
	// program predates the question. It is not the same as no warning.
	ClusterStallsUnknown ClusterStallsState = "unknown"
)

// ClusterMemberStalls is one member's storage stall warning: a
// messages.ErrorClusterStalls* code, its parameters
// (Params.Params(Code) gives the interpolation map) and when it began.
type ClusterMemberStalls struct {
	Code   string
	Params messages.ClusterStalls
	Since  time.Time
}

// ClusterMemberStorageHeadroom is one member's data directory storage
// headroom and member_storage_headroom check outcome (ADR 0109 decision 7).
type ClusterMemberStorageHeadroom struct {
	Level          string    `json:"level"`
	AvailableBytes int64     `json:"available_bytes"`
	TotalBytes     int64     `json:"total_bytes"`
	RequiredBytes  int64     `json:"required_bytes"`
	CriticalBytes  int64     `json:"critical_bytes"`
	SampledAt      time.Time `json:"sampled_at"`
	CheckID        string    `json:"check_id"`
	CheckStatus    string    `json:"check_status"`
	CheckCode      string    `json:"check_code"`
}

// ClusterMemberMaterials is one member's visible data-tier material gaps and
// unstable trust-root files (ADR 0148 decisions 3 and 6).
type ClusterMemberMaterials struct {
	Missing  map[string]ClusterMaterialMissing `json:"missing,omitempty"`
	Unstable map[string]int                    `json:"material_unstable,omitempty"`
}

// ClusterMaterialMissing summarizes one material class's missing wanted files
// on a cluster member.
type ClusterMaterialMissing struct {
	Count         int   `json:"count"`
	OldestSeconds int64 `json:"oldest_seconds"`
}

// ClusterStallsAdvice is the cluster's suggestion. Code is
// messages.ErrorClusterStallsExceedTier, with the tier every member needs
// and the tiers to roll through to it, or
// messages.ErrorClusterStallsTooLongForAnyTier, with the longest stall any
// tier covers.
type ClusterStallsAdvice struct {
	Code          string
	SuggestedTier string
	Steps         []string
	LimitMS       int64
}

// ErrClusterObservationTimeout is returned for a non-positive probe timeout.
var ErrClusterObservationTimeout = errors.New("cluster observation requires a positive probe timeout")

// ClusterObservation observes the control-plane cluster this server belongs
// to, as `cluster-status` does: it reads the member's own files and probes
// the other members' listeners, each probe bounded by timeout, one after the
// other. It changes nothing. A server that is not a cluster member answers
// with Clustered false and no error. Unlike the registrations it may be called
// after Init, and is meant to be called while serving.
func (h *Host) ClusterObservation(ctx context.Context, timeout time.Duration) (ClusterObservation, error) {
	if timeout <= 0 {
		return ClusterObservation{}, ErrClusterObservationTimeout
	}
	if err := ctx.Err(); err != nil {
		return ClusterObservation{}, err
	}
	return observeCluster(ctx, h.cfg, timeout)
}
