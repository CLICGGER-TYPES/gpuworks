package hub

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/coder/websocket"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// ServeWS is the HTTP handler for /api/v1/agent/connect.
//
// The lane query parameter selects the connection role (plan §3.1):
//
//   - absent: legacy/single-lane. One yamux session with the data-lane profile
//     carries every kind. No SessionID is issued.
//   - lane=ctrl: the dedicated control connection (ctrl-lane profile). A random
//     SessionID is issued in Registered so the agent can open a data lane.
//   - lane=data: a data-lane WebSocket. The agent authenticates with a DataHello
//     line before yamux; on success it attaches to the ctrl session.
//
// An unknown lane value is a 400 before the WebSocket upgrade.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	sessionCtx, done, ok := h.sessionWork.begin()
	if !ok {
		refuseSessionsStopped(w)
		return
	}
	defer done()
	lane := r.URL.Query().Get("lane")
	switch lane {
	case "", proto.LaneCtrl, proto.LaneData:
	default:
		messages.WriteHTTPError(w, http.StatusBadRequest, errors.New("unknown lane"))
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// Agents are not browsers; skip origin checks.
		InsecureSkipVerify: true,
	})
	if err != nil {
		h.log.Warn("ws accept failed", "err", err)
		return
	}
	// No overall deadline: this is a long-lived connection. yamux keepalive and
	// the application heartbeat detect death.
	ctx := context.Background()
	netConn := wsconn.WrapCloseNow(websocket.NetConn(ctx, c, websocket.MessageBinary), c.CloseNow)
	stopClose := context.AfterFunc(sessionCtx, func() { _ = netConn.Close() })
	defer stopClose()

	remote := h.agentRemote(r)
	relayedID, relayed := RelayedSession(r.Context())
	if lane == proto.LaneData {
		h.serveDataLane(sessionCtx, netConn, c, remote, relayed, relayedLeg(r.Context()))
		return
	}
	sess, cleanup, err := h.acceptYamuxServerAs(netConn, lane, relayedID, sessionPath{memberRoute: relayed}, remote)
	if err != nil {
		if errors.Is(err, errSmokeHandshake) {
			_ = netConn.Close()
			_ = c.Close(websocket.StatusNormalClosure, "smoke")
			return
		}
		attrs := []any{"err", err, "remote", remote}
		var rejected *handshakeRejectError
		if errors.As(err, &rejected) {
			attrs = append(attrs, "reason", rejected.reason, "token_prefix", rejected.token)
			if rejected.node != "" {
				attrs = append(attrs, "node", rejected.node)
			}
		}
		h.log.Warn("agent session failed", attrs...)
		_ = netConn.Close()
		_ = c.Close(websocket.StatusInternalError, "session")
		return
	}
	if relayed {
		// Another member relays it: the leader checks the member-route
		// connection itself (relay_liveness.go).
		h.trackSessionWork(sess.watchRelay)
	}
	h.serveSession(sess, cleanup, remote)
}

// AgentRemote is the agent's address as this server records it for r.
func (h *Hub) AgentRemote(r *http.Request) string { return h.agentRemote(r) }

// serveRelayedConn runs an agent session on a connection a relay in this
// process opened (RelayInProcess), until the session ends. sessionID is the
// identity the relay gave the agent.
func (h *Hub) serveRelayedConn(netConn net.Conn, lane, sessionID, remote string, path sessionPath) {
	sessionCtx, done, ok := h.sessionWork.begin()
	if !ok {
		_ = netConn.Close()
		return
	}
	defer done()
	stopClose := context.AfterFunc(sessionCtx, func() { _ = netConn.Close() })
	defer stopClose()
	sess, cleanup, err := h.acceptYamuxServerAs(netConn, lane, sessionID, path, remote)
	if err != nil {
		if !errors.Is(err, errSmokeHandshake) {
			h.log.Warn("relayed agent session failed", "err", err, "remote", remote)
		}
		_ = netConn.Close()
		return
	}
	h.serveSession(sess, cleanup, remote)
}
