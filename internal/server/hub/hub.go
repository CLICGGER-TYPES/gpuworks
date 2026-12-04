// Package hub is the server endpoint agents connect to. An agent dials the WS
// route, the connection is adapted to a net.Conn and a yamux session is layered
// on top; the agent then opens the long-lived ctrl stream. The hub authenticates
// per-node tokens, tracks a session table, and
// drives the ctrl protocol (hello/heartbeat/status). Desired-state push and RPC
// dispatch are built on the same Session.
package hub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
	"gpuworks.ai/gpuworks/internal/server/recovery"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
	"gpuworks.ai/gpuworks/internal/version"
)

// Hub manages all agent sessions.
type Hub struct {
	outboundAllowPrivateHosts []string
	readPrivateHosts          func() []string
	store                     *store.Store
	networks                  Networks
	log                       *slog.Logger
	now                       func() time.Time
	agentBinary               func(name string) ([]byte, error) // /dl/ artifacts, for pushed upgrades
	proxies                   *auth.ProxyTrust
	runtimeAssetLoader        func(packageDigest, modelID, file string) ([]byte, error)
	// enginePorts reads the controller's engine port range; nil sends none.
	enginePorts func() proto.PortRange
	// copies are the agents' latest copy progress frames; sessions own them.
	copies *prepobs.Copies
	// retries are the downloads waiting to ask their address again.
	retries *prepobs.Retries

	// Metrics/log ingest sinks (set by the app; decoupled from the
	// tsdb/logstore packages).
	onMetrics         func(nodeUUID string, samples []proto.MetricSample)
	onLogs            func(nodeUUID string, lines []proto.LogLine)
	onLogsWait        func(ctx context.Context, nodeUUID string, lines []proto.LogLine) error // telemetry.go
	onBenchmarkDetail BenchmarkDetailSink
	// onCardChecks and onNodeGone: card_checks.go.
	onCardChecks func(nodeUUID string, nodeID uint, at time.Time, gpus []proto.GPUInfo)
	onNodeGone   func(nodeUUID string)

	// The node queues persist per-node reports (status, heartbeats, image
	// presence, storage) off the session read loops; see statusqueue.go for
	// why those loops must never wait on the store.
	statusQ  *nodeQueue[queuedNodeStatus]
	touchQ   *nodeQueue[time.Time]
	storageQ *nodeQueue[queuedStorageStatus]

	// pushLimiter caps initial desired-state replays and network policy reads. A fleet
	// connecting at once otherwise runs one multi-query replay per session
	// against the store simultaneously, saturating its pool: status reports
	// (whose listener inventory the port allocator relies on) then apply
	// seconds late and allocations collide with listeners that exist but were
	// not yet reported.
	pushLimiter chan struct{}

	mu               sync.RWMutex
	peerRelayMu      sync.Mutex
	peerRelayManager *peerRelayManager
	imageSyncMu      sync.Mutex
	imageSyncOwners  map[string]context.CancelFunc
	sessions         map[string]*Session             // keyed by node UUID
	duplicates       duplicateAgents                 // agent processes trading a node (duplicate_agents.go)
	replaced         map[string]string               // node UUID to the session identity last replaced (relay_replaced.go)
	retiring         retiringLanes                   // data lanes retiring, by node (lane_retiring.go)
	imageWatches     map[[2]uint]map[string]struct{} // active image/node watchers, owned by transfer id
	rejectMu         sync.Mutex
	rejects          []RejectEvent
	upgradeMu        sync.RWMutex
	upgradeErrors    map[string]string
	upgradeObserver  func(agentupgrade.Observation)
	reconnectMu      sync.Mutex
	reconnect        map[string]reconnectState

	reconnectAttempts map[string]*serverDialReconnectAttempt

	// usage counts agent-link failures for the usage report; nil counts
	// nothing.
	usage *usagereport.Counters

	// sessionWork is store work a session started. Close the store only after
	// it finishes, or a write can recreate a WAL file under a directory removal.
	sessionWork sessionLifetime

	// waits wakes whoever waits for one node's session when that node's
	// entry in sessions changes (session_waits.go).
	waits sessionWaits
	// recent keeps Reconnecting's answers briefly (session_wait.go).
	recent reconnectingAnswers
}

type reconnectState struct {
	failures int
	next     time.Time
}

// RejectEvent is a bounded, process-local record of a failed agent handshake.
// It deliberately contains only a token prefix so the diagnostic endpoint can
// help operators find a typo without turning the server into a credential log.
type RejectEvent struct {
	TokenPrefix string    `json:"token_prefix"`
	Reason      string    `json:"reason"`
	Remote      string    `json:"remote"`
	At          time.Time `json:"at"`
}

// SetRuntimeAssetLoader wires the catalog package boundary. Persisted desired
// state contains only immutable references; the hub loads bytes just before an
// authenticated push and only for agents that did not acknowledge the SHA.
func (h *Hub) SetRuntimeAssetLoader(loader func(packageDigest, modelID, file string) ([]byte, error)) {
	h.runtimeAssetLoader = loader
}

// SetUsageCounters wires the usage report's in-process counters. Call before
// the first agent connects.
func (h *Hub) SetUsageCounters(c *usagereport.Counters) { h.usage = c }

// SetSinks wires the metrics/log ingest callbacks.
func (h *Hub) SetSinks(onMetrics func(string, []proto.MetricSample), onLogs func(string, []proto.LogLine)) {
	h.onMetrics = onMetrics
	h.onLogs = onLogs
}

// New builds a Hub.
func New(st *store.Store, log *slog.Logger) *Hub {
	h := &Hub{
		store:         st,
		networks:      network.New(st, network.StoreCatalog{Store: st}),
		log:           log,
		now:           time.Now,
		sessions:      make(map[string]*Session),
		upgradeErrors: make(map[string]string),
		reconnect:     make(map[string]reconnectState),
		touchQ:        newTouchQueue(log, st),
		pushLimiter:   make(chan struct{}, initialPushConcurrency),
		copies:        prepobs.NewCopies(),
		retries:       prepobs.NewRetries(),
	}
	h.statusQ = newStatusQueue(h)
	h.storageQ = newStorageQueue(h)
	return h
}

// RunNodeQueues drains the per-node report queues (status, heartbeats,
// image presence, storage) until ctx ends. Call exactly once from the app's
// background loops; submitting works without it (bounded, and the next
// periodic report supersedes what was dropped), but reports would never
// persist. It returns once all workers have stopped, so shutdown never closes
// the store under a write in flight.
func (h *Hub) RunNodeQueues(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(4)
	go func() { defer wg.Done(); h.statusQ.run(ctx) }()
	go func() { defer wg.Done(); h.touchQ.run(ctx) }()
	go func() { defer wg.Done(); h.storageQ.run(ctx) }()
	go func() { defer wg.Done(); h.RunPeerTransferMetrics(ctx) }()
	wg.Wait()
}

func (h *Hub) setUpgradeError(uuid, message string) {
	h.upgradeMu.Lock()
	defer h.upgradeMu.Unlock()
	if strings.TrimSpace(message) == "" {
		delete(h.upgradeErrors, uuid)
	} else {
		h.upgradeErrors[uuid] = message
	}
}

// UpgradeErrors returns the latest asynchronous upgrade failure by node UUID.
func (h *Hub) UpgradeErrors() map[string]string {
	h.upgradeMu.RLock()
	defer h.upgradeMu.RUnlock()
	out := make(map[string]string, len(h.upgradeErrors))
	for k, v := range h.upgradeErrors {
		out[k] = v
	}
	return out
}

func (h *Hub) recordReject(token, reason, remote string) {
	token = strings.TrimSpace(token)
	if len(token) > 8 {
		token = token[:8]
	}
	e := RejectEvent{TokenPrefix: token, Reason: strings.TrimSpace(reason), Remote: strings.TrimSpace(remote), At: time.Now().UTC()}
	h.usage.Inc(usagereport.KindProtocol, e.Reason)
	h.rejectMu.Lock()
	defer h.rejectMu.Unlock()
	if len(h.rejects) >= 64 {
		copy(h.rejects, h.rejects[1:])
		h.rejects = h.rejects[:63]
	}
	h.rejects = append(h.rejects, e)
}

// RecentRejects returns newest-first handshake rejection diagnostics.
func (h *Hub) RecentRejects() []RejectEvent {
	h.rejectMu.Lock()
	defer h.rejectMu.Unlock()
	out := make([]RejectEvent, len(h.rejects))
	for i := range h.rejects {
		out[len(h.rejects)-1-i] = h.rejects[i]
	}
	return out
}

// SetProxyTrust sets who may assert an agent's source via X-Forwarded-For.
// Without one XFF is ignored, so a direct client cannot spoof LastRemoteAddr.
func (h *Hub) SetProxyTrust(p *auth.ProxyTrust) { h.proxies = p }

// agentRemote is where an agent connected from: the client as every other
// part of the server names it (auth.ProxyTrust.ClientAddr), with the peer's
// port while that client is the peer itself.
func (h *Hub) agentRemote(r *http.Request) string {
	client := h.proxies.ClientAddr(r)
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); client == "unknown" || (err == nil && ip != nil && ip.String() == client) {
		return r.RemoteAddr
	}
	return client
}

// SessionCount returns the number of live agent sessions (for /healthz, tests).
func (h *Hub) SessionCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.sessions)
}

// DialAgentWithSecret connects to an agent running in server_dial listen mode,
// proving knowledge of the install token that the agent was started with.
func (h *Hub) DialAgentWithSecret(ctx context.Context, addr, secret string) error {
	return h.dialAgentWithSecret(ctx, addr, secret, 10*time.Second)
}

// tcpTimeout only bounds opening the socket. Authentication keeps its own
// deadline; the caller's context can cancel either stage of the handshake.
func (h *Hub) dialAgentWithSecret(ctx context.Context, addr, secret string, tcpTimeout time.Duration) error {
	sessionCtx, done, ok := h.sessionWork.begin()
	if !ok {
		return errSessionsStopped
	}
	defer done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopDial := context.AfterFunc(sessionCtx, cancel)
	defer stopDial()
	if strings.TrimSpace(secret) == "" {
		return errors.New("server_dial requires node token")
	}
	dialer := net.Dialer{Timeout: tcpTimeout}
	netConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("server_dial tcp dial: %w", err)
	}
	stopSession := context.AfterFunc(sessionCtx, func() { _ = netConn.Close() })
	keepSession := false
	defer func() {
		if !keepSession {
			stopSession()
		}
	}()
	closed := make(chan struct{})
	stopClose := context.AfterFunc(ctx, func() {
		_ = netConn.Close()
		close(closed)
	})
	defer stopClose()
	if err := netConn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		_ = netConn.Close()
		return err
	}
	dualLane, err := h.serverDialServerAuthLane(netConn, secret, proto.LaneCtrl, "", "")
	if err != nil {
		_ = netConn.Close()
		return err
	}
	if err := netConn.SetDeadline(time.Time{}); err != nil {
		_ = netConn.Close()
		return err
	}
	lane := ""
	if dualLane {
		lane = proto.LaneCtrl
	}
	sess, cleanup, err := h.acceptYamuxServer(netConn, lane, addr)
	if err != nil {
		_ = netConn.Close()
		return err
	}
	if !stopClose() {
		<-closed
		cleanup()
		return ctx.Err()
	}
	if sess.NodeUUID != "" {
		if err := h.store.FillNodeServerDialAddress(sess.NodeUUID, addr); err != nil {
			h.log.Warn("persist server_dial address failed", "node", sess.NodeUUID, "addr", addr, "err", err)
		}
	}
	if dualLane && sess.HasCap(proto.CapPeerRelayV1) {
		// Negotiated data traffic waits for its physical lane even before the
		// first successful attach; it must never borrow the control connection.
		sess.dataMu.Lock()
		sess.dataEver = true
		sess.dataMu.Unlock()
		h.trackSessionWork(func() { h.runServerDialDataLane(sess, addr, secret) })
	}
	// Counted before it starts, so a waitSessionWork that runs first waits.
	keepSession = true
	h.trackSessionWork(func() {
		defer stopSession()
		h.serveSession(sess, cleanup, addr)
	})
	return nil
}

// RunServerDialReconnect redials registered reverse-connect nodes after server
// restarts and transient disconnects. Registered nodes authenticate with their
// stored per-node token.
func (h *Hub) RunServerDialReconnect(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	h.reconnectServerDial(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.reconnectServerDial(ctx)
		}
	}
}

func (h *Hub) reconnectServerDial(ctx context.Context) {
	// The owner's context bounds discovery: a member that lost database
	// quorum must still stop this loop when its business generation ends.
	nodes, err := h.store.ServerDialNodesContext(ctx)
	if err != nil {
		h.log.Warn("list server_dial nodes failed", "err", err)
		return
	}
	for i := range nodes {
		_ = h.reconnectServerDialNode(ctx, &nodes[i], false)
	}
}

func serverDialReconnectDelay(failures int) time.Duration {
	return recovery.Backoff(failures, 10*time.Second, 3, 5*time.Minute)
}

// ResetServerDialBackoff forgets a node's failed redials, so the next round
// dials it at once: recovery found the provider moved its agent.
func (h *Hub) ResetServerDialBackoff(uuid string) {
	h.reconnectMu.Lock()
	delete(h.reconnect, uuid)
	if attempt := h.reconnectAttempts[uuid]; attempt != nil {
		attempt.reset = true
	}
	h.reconnectMu.Unlock()
}

// ServerDialRecoveryReady lets the SSH recovery layer wait until the cheaper
// reverse-dial path has reached its maximum backoff tier.
func (h *Hub) ServerDialRecoveryReady(uuid string) bool {
	h.reconnectMu.Lock()
	defer h.reconnectMu.Unlock()
	state, ok := h.reconnect[uuid]
	return ok && serverDialReconnectDelay(state.failures) >= 5*time.Minute
}

// acceptYamuxServer builds the ctrl-side yamux session. lane selects the yamux
// profile: proto.LaneCtrl uses the fixed 256 KiB control profile and issues a
// random SessionID (returned in Registered) so the agent may open a data lane;
// an empty lane keeps the single adaptive data profile (legacy/single-lane and
// older server_dial agents), which never issues a SessionID or opens a data lane.
func (h *Hub) acceptYamuxServer(netConn net.Conn, lane string, remoteOpt ...string) (*Session, func(), error) {
	return h.acceptYamuxServerAs(netConn, lane, "", remoteOpt...)
}

// acceptYamuxServerAs is acceptYamuxServer for a connection another cluster
// member relays: sessionID, when set, is the identity that member already
// gave the agent, so the agent's data lane keeps matching this session.
func (h *Hub) acceptYamuxServerAs(netConn net.Conn, lane, sessionID string, remoteOpt ...string) (*Session, func(), error) {
	profile := proto.LaneData
	if lane == proto.LaneCtrl {
		profile = proto.LaneCtrl
	}
	ycfg := laneYamuxConfig(profile, &slogWriter{log: h.log})
	ysess, err := yamux.Server(netConn, ycfg, nil)
	if err != nil {
		return nil, nil, err
	}

	// The agent opens the ctrl stream first.
	ctrl, err := ysess.AcceptStream()
	if err != nil {
		_ = ysess.Close()
		return nil, nil, err
	}
	hdr, err := readStreamHeader(ctrl)
	if err != nil || hdr.Kind != proto.StreamCtrl {
		_ = ysess.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("bad ctrl stream kind: %s", hdr.Kind)
	}

	sess := newSession(h, ysess, ctrl, remoteOpt...)
	if lane == proto.LaneCtrl {
		id, genErr := sessionID, error(nil)
		if id == "" {
			id, genErr = newSessionID()
		}
		if genErr != nil {
			sess.End(endHandshakeFailed)
			return nil, nil, genErr
		}
		sess.sessionID = id
	}
	// handshake registers the session (non-smoke) before it sends Registered.
	if err := sess.handshake(); err != nil {
		// go-yamux does not flush queued frames on Close; give the agent a
		// chance to read the reject/smoke reply written during handshake.
		sess.flushCtrlBeforeClose()
		sess.End(endHandshakeFailed)
		h.deregister(sess)
		return nil, nil, err
	}
	// Every ctrl teardown passes here or through the read loop; both end the
	// session (End), which ends its data lane.
	cleanup := func() {
		sess.End(retireSessionClosed)
		h.deregister(sess)
		_ = netConn.Close()
	}
	return sess, cleanup, nil
}

// serveSession runs a session until it ends. Its caller counts it in the
// session work, before it starts.
func (h *Hub) serveSession(sess *Session, cleanup func(), remote string) {
	defer cleanup()
	h.log.Info("agent connected", "node", sess.NodeUUID, "remote", remote)
	// Replay full desired state so the agent reconciles from a clean slate.
	// The replay is a multi-query read that storms the store when a fleet
	// connects at once; it must never delay this goroutine's read loop, or
	// every RPC to the node waits behind the replay (see push.go).
	h.trackSessionWork(func() {
		if err := sess.pushInitialState(); err != nil {
			h.log.Warn("push initial state failed", "node", sess.NodeUUID, "err", err)
		}
	})
	sess.ctrlLoop() // blocks until the stream closes
	h.log.Info("agent disconnected", "node", sess.NodeUUID, "reason", sess.endedFor())
}

// register places the session in the table, replacing any prior one.
func (h *Hub) register(s *Session) {
	// Handshakes already resolved this identity. Embedders may construct a
	// session directly; resolve those before taking the global session lock.
	if s.nodeID == 0 {
		if node, err := h.store.NodeByUUID(s.NodeUUID); err == nil {
			s.nodeID = node.ID
		}
	}
	h.mu.Lock()
	old := h.sessions[s.NodeUUID]
	h.sessions[s.NodeUUID] = s
	h.noteReplacedLocked(s, old)
	duplicate, flagged := h.duplicates.observe(s, old, h.now()) // under h.mu: in replacement order
	h.waits.notify(s.NodeUUID)
	h.recent.forget(s.NodeUUID)
	h.mu.Unlock()
	if flagged {
		h.logDuplicateAgents(s, duplicate)
	}
	if old != nil {
		old.End(retireSessionReplaced) // outside h.mu; its cleanup then writes nothing
		// A report write the old session validated under applyCurrent lands
		// before anything this session reports (session_reports.go), and
		// before the copy observations it may have recorded are dropped.
		old.fenceReports()
	}
	h.copies.ForgetNode(s.nodeID)
	h.retries.ForgetNode(s.nodeID)
	_ = h.store.SetNodeState(s.NodeUUID, store.NodeStateOnline)
	_ = h.store.ClearNodeRecovery(s.NodeUUID)
	h.trackSessionWork(func() { h.resumeDirectImageTransfers(s.NodeUUID) })
}

// trackSessionWork counts a child before starting it. Call only while its
// parent is still counted, so StopSessions cannot finish before a late Add.
func (h *Hub) trackSessionWork(fn func()) {
	h.sessionWork.Add(1)
	go func() {
		defer h.sessionWork.Done()
		fn()
	}()
}

// waitSessionWork blocks until session goroutines that use the store return.
func (h *Hub) waitSessionWork() { h.sessionWork.Wait() }

// deregister removes the session and marks the node offline (unless a newer
// session already replaced this one).
func (h *Hub) deregister(s *Session) {
	h.mu.Lock()
	if cur, ok := h.sessions[s.NodeUUID]; ok && cur == s {
		delete(h.sessions, s.NodeUUID)
		h.waits.notify(s.NodeUUID)
		h.recent.forget(s.NodeUUID)
		h.mu.Unlock()
		h.statusQ.forget(s.NodeUUID) // a stale report would mark it online again
		h.storageQ.forget(s.NodeUUID)
		// A report write already validated lands before the offline mark and
		// before its copy observations are dropped.
		s.fenceReports()
		h.copies.ForgetNode(s.nodeID)
		h.retries.ForgetNode(s.nodeID)
		reason := s.endedFor()
		if !endPolicies[reason].keepNode {
			_ = h.store.SetNodeState(s.NodeUUID, store.NodeStateOffline)
		}
		if reason == retireLeaderChanged && h.onBenchmarkDetail != nil {
			h.onBenchmarkDetail.NodeLeft(s.NodeUUID)
		}
		if h.onNodeGone != nil {
			h.onNodeGone(s.NodeUUID)
		}
		return
	}
	h.mu.Unlock()
}

// serverHello builds the hello the server sends back to the agent.
func (h *Hub) serverHello() proto.Hello {
	return proto.Hello{
		ProtoMin: proto.ProtoMin,
		ProtoMax: proto.ProtoMax,
		Version:  version.Version,
		Caps:     []string{proto.CapTelemetryStream, proto.CapInstanceCardRebind},
	}
}
