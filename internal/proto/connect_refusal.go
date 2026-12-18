package proto

// An agent's connect (GET /api/v1/agent/connect, before the WebSocket
// upgrade) can be answered with a refusal that says to come back later: a
// 503 or 429 that carries Retry-After, the refusal header, or both. The server
// gives one while it starts, while its business is closed (no generation, an
// expired proof, a cluster upgrade), while a member cannot reach the leader,
// and while it stops. Such a state ends by itself, so an agent connects again
// after the Retry-After rather than after its growing backoff: the server,
// not the agent's guess, says when to come back.
const (
	// RefusalHeader names, on such a refusal, why the server refused. The
	// agent looks at whether it is there, and at whether the code is one of
	// a state an operator has to end (RefusalPersists), whose codes keep
	// their meaning; any other code is a diagnostic and may change between
	// releases.
	RefusalHeader = "X-Gpuworks-Refusal"
	// RefusalStopping is the code of a connect refused because the server
	// process, or the business generation that admitted the request, is
	// stopping.
	RefusalStopping = "stopping"
	// RefusalBusinessReadsUnavailable is the code of readyz's 503 when the
	// business database read is unavailable: a failed background read, a
	// generation's first read not yet finished, a background reader not
	// running, or a single server whose store or signer is absent. It is a
	// non-persistent refusal so entries keep the member in the answering class
	// rather than treating it as dead (ADR 0153 decision 6).
	RefusalBusinessReadsUnavailable = "business_reads_unavailable"
	// ConnectRetryAfterSeconds is the Retry-After the server gives a refusal
	// for a state that ends by itself. A cluster upgrade, which lasts
	// minutes, gives its own (5 s). An agent that gets a refusal code
	// without Retry-After (a server from before Retry-After was given)
	// waits this too.
	ConnectRetryAfterSeconds = 2
)

// Refusal codes of states that do not end by themselves: an operator has to
// act. The server gives them without Retry-After, and an agent that gets one
// keeps its usual backoff whatever the answer says.
const (
	RefusalMemberRevoked    = "member_revoked"            // the database refused this member's admission: it was revoked
	RefusalIdentityConflict = "cluster_identity_conflict" // the database is another cluster's, or its protocol is not this program's
	RefusalTargetNotCurrent = "target_not_current"        // the member runs a version that is not the cluster's current one
	RefusalPeerNotAdmitted  = "forward_peer_not_admitted" // the forwarding member is not admitted (a 403)
	RefusalDataSuperseded   = "cluster_data_superseded"   // the member's data is from before a restore of its cluster
)

// RefusalPersists reports a refusal code of a state that does not end by
// itself.
func RefusalPersists(code string) bool {
	switch code {
	case RefusalMemberRevoked, RefusalIdentityConflict, RefusalTargetNotCurrent, RefusalPeerNotAdmitted, RefusalDataSuperseded:
		return true
	}
	return false
}
