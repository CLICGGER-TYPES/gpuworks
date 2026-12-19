package app

import "gpuworks.ai/gpuworks/internal/proto"

// businessRefusalHeader names, on a refused request, why this member did not
// serve it. The value is one of businessRefusalCodes and nothing else: the
// refusal is answered before authentication, so it carries no address, no
// identity and no text from the request. It is a diagnostic for operators
// and collectors, documented in docs/explanation/control-plane-cluster.md;
// the codes may change between releases. The agent's connect reads it too
// (proto.RefusalHeader): a 503 with it says to come back later.
const businessRefusalHeader = proto.RefusalHeader

// Why a member refuses business.
const (
	refusalNoGeneration             = "no_business_generation"              // no business generation is installed
	refusalGenerationChanged        = "generation_changed"                  // the generation was withdrawn under the request
	refusalClusterUpgrade           = "cluster_upgrade"                     // business is closed for a cluster upgrade
	refusalNoHandler                = "no_business_handler"                 // the member has no business handler or no store
	refusalSessionsUnroutable       = "sessions_not_routable"               // the member cannot accept session calls
	refusalTargetNotCurrent         = proto.RefusalTargetNotCurrent         // the member's target version is not current
	refusalProofNotEligible         = "proof_not_eligible"                  // the member handler found the proof not eligible
	refusalProofMissing             = "proof_missing"                       // no material proof has succeeded yet
	refusalProofExpired             = "proof_expired"                       // the last proof's admission ran out
	refusalProofStopped             = "proof_stopped"                       // the proof worker was stopped
	refusalProofRunCanceled         = "proof_run_canceled"                  // the proof worker's run was cancelled
	refusalProofCanceled            = "proof_canceled"                      // the proof in progress was cancelled
	refusalMemberRevoked            = proto.RefusalMemberRevoked            // the database refused this member's admission: it was revoked
	refusalIdentityConflict         = proto.RefusalIdentityConflict         // the database is another cluster's, or its protocol is not this program's
	refusalDataSuperseded           = proto.RefusalDataSuperseded           // a member of the same cluster is at a higher generation: this member's data is from before a restore
	refusalProofHeadroom            = "proof_headroom"                      // readiness only: the proof ends too soon to advertise
	refusalRequestDeadline          = "request_deadline"                    // readiness only: the background business read has run past its bound
	refusalBusinessReadsUnavailable = proto.RefusalBusinessReadsUnavailable // readiness only: the business read failed, has not finished yet, is not running, or single-server store/signer is absent
	refusalNoKnownLeader            = "no_known_leader"                     // no leader was observed lately, or this member's database node knows none
	refusalNotTheLeader             = "not_the_leader"                      // a forwarded request reached a member that does not lead
	refusalLeaderUnreachable        = "leader_unreachable"                  // the request could not be forwarded to the leader
	refusalClockSkew                = "clock_skew"                          // this member's clock differs from the leader's beyond the limit
	refusalStorageFull              = "storage_full"                        // this leader's data directory headroom is critical and no ok voter can take over (507)
	refusalPeerUnidentified         = "forward_peer_unidentified"           // a forwarded request without a member certificate
	refusalForwardNotReady          = "forward_not_ready"                   // the member route is not set up on this member
	refusalPeerUndecided            = "forward_peer_undecided"              // no answer about the forwarding member's admission
	refusalPeerNotAdmitted          = proto.RefusalPeerNotAdmitted          // the forwarding member is not admitted (403)
	// refusalStopping is the code of the stop refusals (answerStopping, and
	// the hub's when its sessions are stopped). It is not counted in
	// business_refusals: the process, or the generation, that answers it is
	// going away, and nothing reads its count after.
	refusalStopping = proto.RefusalStopping
	refusalOther    = "other" // a reason this list does not name
)

// businessRefusalCodes is the one list of the values the header can carry.
var businessRefusalCodes = []string{
	refusalNoGeneration, refusalGenerationChanged, refusalClusterUpgrade, refusalNoHandler,
	refusalSessionsUnroutable, refusalTargetNotCurrent,
	refusalProofNotEligible, refusalProofMissing, refusalProofExpired, refusalProofStopped,
	refusalProofRunCanceled, refusalProofCanceled, refusalMemberRevoked, refusalIdentityConflict, refusalDataSuperseded, refusalProofHeadroom,
	refusalRequestDeadline, refusalBusinessReadsUnavailable,
	refusalNoKnownLeader, refusalNotTheLeader, refusalLeaderUnreachable, refusalClockSkew, refusalStorageFull,
	refusalPeerUnidentified, refusalForwardNotReady, refusalPeerUndecided, refusalPeerNotAdmitted,
	refusalStopping, refusalOther,
}
