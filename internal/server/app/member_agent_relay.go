//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// memberLeaderHold is the base hold window (10 s, stretched by the storage
// tier) for which a former leader that can no longer observe itself as leader
// may keep holding agent sessions before releasing them (ADR 0109 decisions 1
// and 2, ADR 0110, GWKS-830).
const memberLeaderHold = 10 * time.Second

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
	if f.sessionsUnheld() {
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

// sessionHoldExpired reports whether this member last observed itself as
// leader and has gone past memberLeaderHold (10 s stretched by the storage
// tier, ADR 0109 decisions 1 and 2, GWKS-830) without a fresh self-leader
// observation. Followers return false so their relayed connections remain
// governed by probeLeaderRoute and memberReachDropAfter.
func (f *memberForward) sessionHoldExpired() bool {
	if f == nil {
		return false
	}
	observation := f.observed.Load()
	if observation == nil || observation.leader == 0 {
		return false
	}
	id := f.memberID()
	if id == 0 || observation.leader != id {
		return false
	}
	return time.Since(observation.at) > cluster.ProcessStorageTier().Stretch(memberLeaderHold)
}

// sessionsUnheld reports whether this member must no longer hold or accept
// agent sessions: its database node lost the majority or knew no leader past
// NodeLeaderHold, or its self-leader observation aged past memberLeaderHold.
func (f *memberForward) sessionsUnheld() bool {
	return f.readinessNodeLost() || f.sessionHoldExpired()
}

// dropIfNodeLost drops this member's agent sessions when its database node has
// lost the majority or known no leader past the hold, and reports whether it
// was lost. Callers (observeLeaderOnce) short-circuit on this only for
// database node loss, never for sessionHoldExpired, so a former leader whose
// hold expired keeps polling f.leader and recovers once connectivity heals.
func (f *memberForward) dropIfNodeLost() bool {
	if !f.readinessNodeLost() {
		return false
	}
	f.dropSessionsOnNodeLoss()
	return true
}

// dropIfSessionHoldExpired drops this member's agent sessions once a former
// leader's self-leader observation ages past memberLeaderHold (10 s * tier,
// ADR 0109 decisions 1 and 2, GWKS-830), without blocking observeLeaderOnce
// from polling f.leader and healing when the partition clears.
func (f *memberForward) dropIfSessionHoldExpired() {
	if !f.sessionHoldExpired() {
		return
	}
	f.dropSessionsOnNodeLoss()
}

// dropSessionsOnNodeLoss ends the agent sessions this member still holds once
// its database node has lost the majority or known no leader past the hold
// (readyz answers no_known_leader, GWKS-921).
//
// Hub.DropSessions runs first so every live hub session ends as leader_changed
// (keeping the node online in the store and retiring data lanes so in-flight
// streams finish), before AgentRelay.DropAll closes the agent-facing control
// sockets of a member that was leading. A follower's relayed connections stay
// governed by probeLeaderRoute's route verdict and floor (memberReachDropAfter)
// so a brief split-vote election does not drop them unnecessarily.
func (f *memberForward) dropSessionsOnNodeLoss() {
	closed := 0
	if f.sessions != nil && f.drop != nil {
		if closed = f.sessions(); closed > 0 {
			f.drop()
		}
	}
	id := f.memberID()
	dropped := 0
	if f.agents != nil && (closed > 0 || (id != 0 && f.lastObservedLeader() == id)) {
		dropped = f.agents.relay.DropAll()
	}
	if f.log != nil && (closed > 0 || dropped > 0) {
		f.log.Info("dropped agent sessions on a member whose database node knows no leader",
			"this_member", id, "agent_sessions_closed", closed, "relayed_sessions_closed", dropped)
	}
}

func (m *memberAgentRelay) serve(w http.ResponseWriter, r *http.Request) {
	m.relay.ServeWS(w, r, m.remote(r))
}

func (m *memberAgentRelay) attach(ctx context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
	if m.forward.sessionsUnheld() {
		return nil, 0, false, nil
	}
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
