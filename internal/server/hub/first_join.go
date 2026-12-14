package hub

import (
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var errGrowthRefused = errors.New("the server refuses growth and this node has never joined")

// SetJoinRefusal makes refusal the answer to whether a node that has never
// joined may join now: nil lets it, a refusal turns its agent's first
// connection away with the refusal's code (proto.RejectGrowthRefused). A
// server whose limit refuses growth (ADR 0131) sets it; without it every
// node may join. refusal runs on every handshake of a node that has never
// joined and must answer from a snapshot, without I/O. Call it before the
// sessions start.
func (h *Hub) SetJoinRefusal(refusal func() *messages.ProductError) { h.joinRefusal = refusal }

// refuseFirstJoin turns away the connection of a node that has never joined
// (store.Node.HasJoined) while the server refuses growth, for an agent that
// dials and one the server dials alike: a node that joins is growth, as
// adding it is. A node that joined before reconnects under any limit. The
// node keeps the reason as its last refusal, which its next accepted
// session clears; the agent connects again after its wait.
func (s *Session) refuseFirstJoin(n *store.Node, token string) error {
	if s.hub.joinRefusal == nil || n.HasJoined() {
		return nil
	}
	refusal := s.hub.joinRefusal()
	if refusal == nil {
		return nil
	}
	if err := s.hub.store.SetNodeReject(n.UUID, proto.RejectGrowthRefused); err != nil {
		s.hub.log.Warn("record node refusal failed", "node", n.UUID, "err", err)
	}
	s.hub.recordReject(token, proto.RejectGrowthRefused, s.remote)
	_ = s.send(proto.TReject, 0, proto.Reject{Reason: proto.RejectGrowthRefused, Code: refusal.Code(), Detail: refusal.Error()})
	return &handshakeRejectError{reason: proto.RejectGrowthRefused, token: tokenPrefix(token), node: n.UUID, err: errGrowthRefused}
}

// tokenPrefix is the part of a node token the server's log may carry.
func tokenPrefix(token string) string {
	token = strings.TrimSpace(token)
	if len(token) > 8 {
		return token[:8]
	}
	return token
}
