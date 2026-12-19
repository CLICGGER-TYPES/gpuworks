//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"

	"github.com/coder/websocket"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// memberAgentRelay is a member's use of hub.AgentRelay: the agent connections
// this member accepts stay here, each attached to the member that leads. When
// this member leads, the other end is its own hub over an in-process pipe;
// otherwise it is the leader's hub, reached on the member route.
type memberAgentRelay struct {
	forward *memberForward
	relay   *hub.AgentRelay
	// local opens a connection to an agent session of this member's hub and
	// returns the relay's end (hub.RelayInProcess); remote is the agent's
	// address for a request.
	local  func(lane, sessionID, remote string) net.Conn
	remote func(*http.Request) string
}

func newMemberAgentRelay(f *memberForward, h *hub.Hub) *memberAgentRelay {
	m := &memberAgentRelay{forward: f, local: h.RelayInProcess, remote: h.AgentRemote}
	m.relay = hub.NewAgentRelay(f.log, m.attach, f.observedLeader)
	return m
}

// agentConnect reports an agent opening a connection, on any lane.
func agentConnect(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == agentConnectPath
}

// agentControlConnect reports an agent opening its control connection. Its
// data lane is an ordinary upgrade: it is bound to the session identity, so
// it reaches the leader like any other request and is opened again by the
// agent when the leader changes.
func agentControlConnect(r *http.Request) bool {
	if !agentConnect(r) {
		return false
	}
	lane := r.URL.Query().Get("lane")
	return lane == "" || lane == proto.LaneCtrl
}

// serveAgentConnect answers an agent connection on the public listener that
// this member does not pass on as business, and reports whether it did.
//
// While this member's database node has lost the majority, or known no
// leader past the hold (readyz answers no_known_leader then), every agent
// connection is refused at once with 503 no_known_leader, on either lane:
// registering a session or binding a data lane reads the database, and
// that read would wait for the majority, holding the agent until the cut
// heals and then answering from a member that no longer leads (GWKS-921,
// ADR 0110 decision 10.9). The agent dials again through the entry and
// reaches a member that can serve it.
//
// Otherwise a control connection stays with this member whoever leads, and
// is not held here while the route cannot carry its session nor while this
// member's clock is off; a data lane goes on as business and reaches the
// leader like any other request.
func (f *memberForward) serveAgentConnect(w http.ResponseWriter, r *http.Request) bool {
	if !agentConnect(r) {
		return false
	}
	if f.readinessNodeLost() {
		f.refusals.refuse(w, r, refusalNoKnownLeader)
		return true
	}
	if f.agents == nil || !f.routed() || !agentControlConnect(r) {
		return false
	}
	if f.refuseAgentWithoutRoute(w, r) || f.refuseClockSkew(w, r) {
		return true
	}
	f.agents.serve(w, r)
	return true
}

func (m *memberAgentRelay) serve(w http.ResponseWriter, r *http.Request) {
	m.relay.ServeWS(w, r, m.remote(r))
}

func (m *memberAgentRelay) attach(ctx context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
	leader, known := m.forward.observedLeader()
	if !known {
		return nil, 0, false, nil
	}
	if leader == m.forward.memberID() {
		return m.local(lane, sessionID, remote), leader, true, nil
	}
	proxy := m.forward.proxyTo(leader)
	if proxy == nil {
		return nil, 0, false, nil
	}
	m.forward.mu.Lock()
	address := m.forward.routes[leader]
	m.forward.mu.Unlock()
	target := url.URL{Scheme: "wss", Host: address, Path: agentConnectPath}
	if lane != "" {
		target.RawQuery = "lane=" + url.QueryEscape(lane)
	}
	header := http.Header{}
	// The leader records the agent's address, not this member's.
	if _, _, err := net.SplitHostPort(remote); err != nil {
		remote = net.JoinHostPort(remote, "0")
	}
	header.Set(memberForwardRemoteHeader, remote)
	if sessionID != "" {
		header.Set(memberForwardSessionHeader, sessionID)
	}
	//nolint:bodyclose // coder/websocket.Dial owns handshake bodies; NetConn below owns the upgraded connection.
	ws, _, err := websocket.Dial(ctx, target.String(), &websocket.DialOptions{HTTPClient: &http.Client{Transport: proxy.Transport}, HTTPHeader: header})
	if err != nil {
		return nil, 0, false, errors.Join(errors.New("leader did not accept the relayed agent session"), err)
	}
	return wsconn.WrapCloseNow(websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws.CloseNow), leader, true, nil
}
