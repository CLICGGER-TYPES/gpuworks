package hub

import "slices"

// maxReplacedSessionIDs bounds how many replaced session identities are kept
// per node. Remembering more than the single most recent replacement stops a
// half-open relay from an earlier VIP/member move from reclaiming the node
// after a subsequent reconnect rotated the latest entry.
const maxReplacedSessionIDs = 8

// A relayed agent connection (agent_relay.go) outlives its session here: the
// member holding it opens a new session whenever this one ends. That is right
// after a change of serving member and wrong after a replacement. When the
// agent connects again (its address moved to another entry host, a load
// balancer failed over) the connection it left may stay half open on the
// member that held it for as long as the keepalive allows; that member's
// relay and the new connection's would then replace each other's session
// without end, and so would two agent processes sharing a node.
//
// So the hub remembers, per node, the identities of sessions a different one
// recently replaced, and refuses those identities when they come back. The
// refusal ends the relayed connection, as replacing a session ends a direct
// one. Only a relay presents an identity twice: a direct connection is given
// a fresh one. Bounded per node, in memory; a member that starts serving knows
// none, and learns them at each replacement.

// noteReplacedLocked records that s takes the node from old. Callers hold h.mu.
func (h *Hub) noteReplacedLocked(s, old *Session) {
	if old == nil || old.sessionID == "" || old.sessionID == s.sessionID {
		return
	}
	if h.replaced == nil {
		h.replaced = map[string][]string{}
	}
	ids := h.replaced[s.NodeUUID]
	if i := slices.Index(ids, old.sessionID); i >= 0 {
		ids = slices.Delete(ids, i, i+1)
	}
	ids = append(ids, old.sessionID)
	if len(ids) > maxReplacedSessionIDs {
		ids = ids[len(ids)-maxReplacedSessionIDs:]
	}
	h.replaced[s.NodeUUID] = ids
}

// sessionReplaced reports whether sessionID is the identity of a session
// another one took the node from.
func (h *Hub) sessionReplaced(nodeUUID, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return slices.Contains(h.replaced[nodeUUID], sessionID)
}
