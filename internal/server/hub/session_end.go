package hub

import (
	"errors"
	"slices"

	"github.com/libp2p/go-yamux/v5"
)

// An agent session ends in exactly one place, End, whatever ends it (ADR
// 0110). The first reason wins; a later End does nothing. What becomes of the
// session's data lane, and whether the node is written offline, is looked up
// by that reason in one table (endPolicies), so no caller handles the lane or
// the node's state itself.
//
// End does only the connection and lane work, synchronously: it records the
// end and takes the data lane off under dataMu, marks the session closed,
// closes the ctrl yamux and the ctrl stream, and applies the lane policy. The
// store work stays on the session's own goroutine, which drains its reports
// and then deregisters it (serveSession's cleanup), so ending many sessions
// at once costs no serial store writes.
//
// End is never called with h.mu or another of the session's locks held: it
// takes dataMu, and register ends the session it replaces after releasing
// h.mu.

// Reasons a session ends, as logged and looked up in endPolicies. The four
// retirement reasons of ADR 0096 (lane_retire.go) keep their values.
const (
	endCtrlWriteFailed  = "ctrl_write_failed"
	endCtrlWriteTimeout = "ctrl_write_timeout"
	endHandshakeFailed  = "handshake_failed"
	// endRevoked is the node's credentials or record going away (Kick):
	// token rotation, node deletion, a Kubernetes or Slurm node gone.
	endRevoked = "revoked"
	// endLaneDead is a lane confirmed dead (detachDataIfCurrent); the
	// session goes on.
	endLaneDead = "lane_dead"
	// endRelayLost is a session relayed over the member route whose
	// connection stopped answering pings (relay_liveness.go).
	endRelayLost = "relay_lost"
	// endStopping is a session whose connection ended while the server
	// process stops (Hub.MarkStopping); see stopTakes. Named as the refusal
	// a stopping server answers new connections with (proto.RefusalStopping).
	endStopping = "stopping"
)

// stopTakes are the ends a closing connection gives a session. Once the
// server stops they are the stop's doing, or cannot be told from it, so the
// session ends as stopping instead. The ends something else decides
// (revoked, leader_changed, session_replaced, relay_lost) and a ctrl write
// that timed out with the connection still up keep their own.
// handshake_failed's lane policy turns from close to retire with it, which
// changes nothing: a session whose handshake failed has no lane yet.
var stopTakes = map[string]bool{
	retireSessionClosed: true,
	endCtrlWriteFailed:  true,
	endHandshakeFailed:  true,
}

// endPolicy is what an end does to the session's data lane and to the node.
type endPolicy struct {
	// retire: a lane of an agent that declared proto.CapDataLaneRetire is
	// retired; otherwise, and for every agent when false, it is closed.
	retire bool
	// keepNode: the node's stored state is not written when the session
	// leaves the table. A member that stops leading must not overwrite the
	// online mark the new leader may already have written, and a server that
	// stops leaves the node as the next process will find it.
	keepNode bool
	// closeRetiring: every lane already retiring for the node is closed too,
	// whichever session retired it (lane_retiring.go), their tunnels with
	// them; otherwise they run to their end.
	closeRetiring bool
}

// endPolicies is the table of ADR 0110 decision 2. A lane already retiring is
// left to run out under every reason but revoked, while it answers pings
// (relay_liveness.go); the end of the session work (StopSessions) closes it
// through its context.
var endPolicies = map[string]endPolicy{
	retireSessionClosed:   {retire: true},
	endCtrlWriteFailed:    {retire: true},
	endCtrlWriteTimeout:   {},
	retireLeaderChanged:   {retire: true, keepNode: true},
	endStopping:           {retire: true, keepNode: true},
	retireSessionReplaced: {retire: true},
	endHandshakeFailed:    {},
	endRevoked:            {closeRetiring: true},
	// The path the session took is gone, and its lane most likely went the
	// same way: retired, its tunnels would run to their timeouts (ADR 0110
	// decision 10).
	endRelayLost:       {},
	retireLaneReplaced: {retire: true},
	endLaneDead:        {},
}

// End ends the session for reason; see the file comment. A connection that
// ends while the server stops ends it as stopping (stopTakes), and one this
// member's relay closed to move the agent to the member that leads now, as
// leader_changed (session_path.go). In order: under
// dataMu it records the reason, takes the current data lane off (dataLaneRoute
// no longer sees it) and closes closed, waking what waits on the session; then
// it closes the ctrl yamux and the ctrl stream, and ends the lane it took off
// as the reason's policy says. A lane that attaches afterwards finds the
// reason (attachData).
//
// The yamux closes before the stream: on a connection that no longer carries,
// closing the stream alone can wait on a full send queue (go-yamux puts no
// limit on it), while closing the session ends its streams with it.
func (s *Session) End(reason string) {
	if stopTakes[reason] {
		switch {
		case s.hub != nil && s.hub.sessionWork.serverStopping.Load():
			reason = endStopping
		case s.path.movedAway():
			// This member's relay moved the agent to the member that leads
			// now (session_path.go).
			reason = retireLeaderChanged
		}
	}
	policy := endPolicies[reason]
	s.dataMu.Lock()
	if s.endReason != "" {
		s.dataMu.Unlock()
		return
	}
	s.endReason = reason
	if s.dataDial != nil {
		s.dataDial.cancel()
	}
	lane := s.data
	if lane != nil {
		s.data = nil
		s.takeOffLocked(lane)
		s.notifyDataChangeLocked()
	}
	close(s.closed)
	s.dataMu.Unlock()
	if q := s.reportQ.Load(); q != nil {
		q.wake() // a read loop waiting on a full queue gives up
	}
	if s.ysess != nil {
		_ = s.ysess.Close()
	}
	if s.ctrl != nil {
		_ = s.ctrl.Close()
	}
	if lane != nil {
		s.endLane(lane, reason)
	}
	if policy.closeRetiring && s.hub != nil {
		s.hub.retiring.closeNode(s.NodeUUID)
	}
}

// Kick ends the node's live session, if any, as revoked, and closes every
// data lane retiring for the node, whichever session retired it: a credential
// change or a node's removal takes effect at once, on every lane, rather than
// at a keepalive or a reconnect. With no session in the table (the node's
// session ended and its agent has not come back) it still closes them.
//
// A retirement that starts concurrently is not in this close: another end
// taking the first reason (a ctrl break, DropSessions), a concurrent
// register, a late lane's retirement (attachData), or the span in retireLane
// between begin and the index. A retiring lane takes no new streams (none is
// opened on it, and one the agent opens is reset at accept), so on a lane it
// misses only the tunnels already open at revocation run to their end, the
// same exposure as a request opened just before Kick. Closing that window
// would need a per-node revocation mark; it is not kept.
func (h *Hub) Kick(uuid string) {
	if s := h.session(uuid); s != nil {
		s.End(endRevoked)
	}
	h.retiring.closeNode(uuid)
}

// KickNodes kicks (Kick) the deleted nodes ids, named by id as the deletion
// announces them (store.NodeDeleted): the live session of each, and the
// lanes retiring for it, whichever session retired them. Nodes this hub
// holds nothing of are left alone.
func (h *Hub) KickNodes(ids []uint) {
	if len(ids) == 0 {
		return
	}
	gone := make(map[uint]bool, len(ids))
	for _, id := range ids {
		gone[id] = true
	}
	h.mu.RLock()
	var nodes []string
	for uuid, s := range h.sessions {
		if gone[s.nodeID] {
			nodes = append(nodes, uuid)
		}
	}
	h.mu.RUnlock()
	nodes = append(nodes, h.retiring.nodesOf(gone)...)
	slices.Sort(nodes)
	for _, uuid := range slices.Compact(nodes) {
		h.Kick(uuid)
	}
}

// endedFor reports the reason the session ended for, empty while it lives.
func (s *Session) endedFor() string {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	return s.endReason
}

// endLane ends a lane its caller took off the session, as reason's policy
// says.
func (s *Session) endLane(lane *yamux.Session, reason string) {
	if endPolicies[reason].retire && s.retiresLanes() {
		s.retireLane(lane, reason)
		return
	}
	_ = lane.Close()
}

// ctrlWriteEnd is the end a failed ctrl write gives the session. Only the
// ctrl stream's own write deadline (yamux.ErrTimeout) means the agent stopped
// reading ctrl and is in an unknown state, so its lane closes. Anything else
// is a ctrl stream that is gone while the agent may be fine behind it (a
// relay that moved), and so are the connection-level timeouts
// (yamux.ErrKeepAliveTimeout, ErrConnectionWriteTimeout): the connection is
// gone, and the read loop would end the session as session_closed a moment
// later. Those retire the lane, whichever of the two comes first.
func ctrlWriteEnd(err error) string {
	if errors.Is(err, yamux.ErrTimeout) {
		return endCtrlWriteTimeout
	}
	return endCtrlWriteFailed
}

// DropSessions ends every live agent session as leader_changed: their agents
// dial again, and a control-plane member that stopped leading uses it so they
// reach the leader. A session whose agent declared proto.CapDataLaneRetire has
// its data lane retired, so inference streams on it run to their end. The
// list is taken under h.mu and the sessions are ended after releasing it.
func (h *Hub) DropSessions() {
	h.CancelServerDials()
	h.mu.RLock()
	sessions := make([]*Session, 0, len(h.sessions))
	for _, session := range h.sessions {
		sessions = append(sessions, session)
	}
	h.mu.RUnlock()
	for _, session := range sessions {
		session.End(retireLeaderChanged)
	}
}
