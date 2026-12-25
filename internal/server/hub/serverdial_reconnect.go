package hub

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/backoff"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var errServerDialNotLeader = errors.New("server_dial canceled: member does not lead")

type serverDialCancel struct {
	cancel   context.CancelFunc
	canceled *atomic.Bool
}

// serverDialGate tracks in-flight reverse server_dial attempts and enforces a
// leadership check before dialing and before registering a session (GWKS-818).
type serverDialGate struct {
	mu       sync.Mutex
	allowed  func() bool
	cancels  map[uint64]serverDialCancel
	nextID   uint64
	wakeOnce sync.Once
	wake     chan struct{}
}

func (g *serverDialGate) setAllowed(fn func() bool) {
	g.mu.Lock()
	g.allowed = fn
	g.mu.Unlock()
}

func (g *serverDialGate) isAllowed() bool {
	g.mu.Lock()
	fn := g.allowed
	g.mu.Unlock()
	return fn == nil || fn()
}

func (g *serverDialGate) begin(parent context.Context) (context.Context, context.CancelFunc, func(), *atomic.Bool) {
	ctx, cancel := context.WithCancel(parent)
	canceled := &atomic.Bool{}
	g.mu.Lock()
	g.nextID++
	id := g.nextID
	if g.cancels == nil {
		g.cancels = make(map[uint64]serverDialCancel)
	}
	g.cancels[id] = serverDialCancel{cancel: cancel, canceled: canceled}
	g.mu.Unlock()
	untrack := func() {
		g.mu.Lock()
		delete(g.cancels, id)
		g.mu.Unlock()
	}
	return ctx, cancel, untrack, canceled
}

func (g *serverDialGate) cancelAll() {
	g.mu.Lock()
	if len(g.cancels) == 0 {
		g.mu.Unlock()
		return
	}
	cancels := make([]serverDialCancel, 0, len(g.cancels))
	for id, entry := range g.cancels {
		cancels = append(cancels, entry)
		delete(g.cancels, id)
	}
	g.mu.Unlock()
	for _, entry := range cancels {
		entry.canceled.Store(true)
		entry.cancel()
	}
}

func (g *serverDialGate) wakeCh() <-chan struct{} {
	g.wakeOnce.Do(func() { g.wake = make(chan struct{}, 1) })
	return g.wake
}

func (g *serverDialGate) signalWake() {
	g.wakeCh()
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// SetServerDialAllowed sets the leadership predicate checked before dialing or
// registering a reverse server_dial session. Nil allows all dials.
func (h *Hub) SetServerDialAllowed(fn func() bool) {
	h.serverDial.setAllowed(fn)
}

// CancelServerDials cancels every in-flight reverse server_dial attempt so a
// stepped-down member stops dialing before its leader-only workers finish
// shutting down (GWKS-818).
func (h *Hub) CancelServerDials() {
	h.serverDial.cancelAll()
}

// WakeServerDialReconnect wakes RunServerDialReconnect so a newly elected
// leader whose first pass ran before the leader observation settled retries
// immediately instead of waiting a full interval.
func (h *Hub) WakeServerDialReconnect() {
	h.serverDial.signalWake()
}

func (h *Hub) serverDialAllowed() bool {
	return h.serverDial.isAllowed()
}

func (h *Hub) serverDialErr(parentCtx context.Context, canceledByGate *atomic.Bool, err error) error {
	if err == nil || parentCtx.Err() != nil {
		return err
	}
	if canceledByGate.Load() || !h.serverDialAllowed() {
		return errServerDialNotLeader
	}
	return err
}

func (s *Session) checkBeforeRegister() error {
	if s.ysess != nil && s.ysess.IsClosed() {
		return errors.New("connection closed before registration")
	}
	if s.path.serverDial && !s.hub.serverDialAllowed() {
		return errServerDialNotLeader
	}
	return nil
}

// On a control-plane cluster member, a new leadership term's first server_dial
// reconnects may hit an agent still held by the isolated former leader during
// its hold window (10 s * tier, up to 40 s at @200ms). While inside
// serverDialHandoverWindow from term start, failed reconnects cap their retry
// delay at serverDialHandoverMaxDelay without escalating backoff so the new
// leader connects promptly once the former leader releases the session instead
// of climbing 10 s -> 30 s -> 90 s (GWKS-830). Tests may shorten both.
var (
	serverDialHandoverWindow   atomic.Int64 // time.Duration
	serverDialHandoverMaxDelay atomic.Int64 // time.Duration
)

// serverDialOverdueWake bounds how long RunServerDialReconnect sleeps when a
// node's retry deadline already elapsed during an earlier serial dial in the
// same pass, avoiding both slipping a full interval and tight spinning.
const serverDialOverdueWake = 100 * time.Millisecond

func init() {
	serverDialHandoverWindow.Store(int64(40 * time.Second))
	serverDialHandoverMaxDelay.Store(int64(5 * time.Second))
}

// A target is published before its address lookup and remains cancelable
// through the handshake. For data it also spans the connection and retry wait.
type serverDialTarget struct {
	addr   string
	cancel context.CancelFunc
}

type serverDialReconnectAttempt struct {
	serverDialTarget
	done  chan struct{}
	err   error
	reset bool
}

// ReconnectServerDial bypasses backoff for an operator's request, joining an
// existing attempt for this node instead of replacing its session twice.
func (h *Hub) ReconnectServerDial(ctx context.Context, uuid string) error {
	node, err := h.store.NodeByUUID(uuid)
	if err != nil {
		return err
	}
	if node.ConnectMode != agentconf.ServerDial || node.ServerDialAddress == "" {
		return errors.New("node has no server_dial endpoint")
	}
	return h.reconnectServerDialNode(ctx, node, true, time.Time{})
}

func (h *Hub) reconnectServerDialNode(ctx context.Context, node *store.Node, force bool, handoverUntil time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !h.serverDialAllowed() {
		return errServerDialNotLeader
	}
	h.reconnectMu.Lock()
	if attempt := h.reconnectAttempts[node.UUID]; attempt != nil {
		h.reconnectMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-attempt.done:
			return attempt.err
		}
	}
	if h.Online(node.UUID) {
		delete(h.reconnect, node.UUID)
		h.reconnectMu.Unlock()
		return nil
	}
	state := h.reconnect[node.UUID]
	if !force && !state.next.IsZero() && h.now().Before(state.next) {
		h.reconnectMu.Unlock()
		return nil
	}
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	attempt := &serverDialReconnectAttempt{
		serverDialTarget: serverDialTarget{cancel: cancel},
		done:             make(chan struct{}),
	}
	if h.reconnectAttempts == nil {
		h.reconnectAttempts = make(map[string]*serverDialReconnectAttempt)
	}
	h.reconnectAttempts[node.UUID] = attempt
	h.reconnectMu.Unlock()

	// Discovery can predate an address change, e.g. while a different
	// node was handshaking. Only use an address read after tracking began.
	addr, secret, err := h.store.ServerDialEndpoint(dialCtx, node.UUID)
	if err == nil {
		h.reconnectMu.Lock()
		attempt.addr = addr
		h.reconnectMu.Unlock()
		switch {
		case addr == "":
			err = errors.New("node has no server_dial endpoint")
		case secret == "":
			err = errors.New("server_dial reconnect requires a recoverable node token")
		default:
			err = h.dialAgentWithSecret(dialCtx, addr, secret, 5*time.Second)
		}
	}
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}

	allowed := err == nil || h.serverDialAllowed()
	h.reconnectMu.Lock()
	if !attempt.reset && !errors.Is(err, errServerDialNotLeader) && ctx.Err() == nil && allowed {
		if err == nil {
			delete(h.reconnect, node.UUID)
		} else {
			now := h.now()
			if !handoverUntil.IsZero() && now.Before(handoverUntil) {
				delay := min(serverDialReconnectDelay(state.failures+1), time.Duration(serverDialHandoverMaxDelay.Load()))
				state.next = now.Add(delay)
			} else {
				state.failures++
				state.next = now.Add(serverDialReconnectDelay(state.failures))
			}
			h.reconnect[node.UUID] = state
		}
	}
	attempt.err = err
	delete(h.reconnectAttempts, node.UUID)
	close(attempt.done)
	h.reconnectMu.Unlock()
	if attempt.reset && err != nil {
		// A worker joining a manual dial must retry after it leaves the
		// attempts map, not consume the wake by joining the obsolete dial.
		h.WakeServerDialReconnect()
	}
	if err != nil {
		h.log.Debug("server_dial reconnect failed", "node", node.UUID, "addr", addr, "err", err)
	} else {
		h.log.Info("server_dial reconnected", "node", node.UUID, "addr", addr)
	}
	return err
}

// RunServerDialReconnect redials registered reverse-connect nodes after server
// restarts and transient disconnects. Registered nodes authenticate with their
// stored per-node token. It runs for one leadership term and starts each with
// no backoff: what an earlier term, or this member's dials while another
// led, built up is not this term's, so a new leader dials every node at once.
//
// nodes lists the nodes to redial: the leadership term's view of the store
// (store.WithTermContext), so the term's reads end with it. A session a
// redial opens is this member's, as one an agent opens is, and records
// itself through the hub's store.
func (h *Hub) RunServerDialReconnect(ctx context.Context, interval time.Duration, nodes ServerDialNodes) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	h.reconnectMu.Lock()
	h.reconnect = map[string]reconnectState{}
	h.reconnectMu.Unlock()
	var handoverUntil time.Time
	if h.clusterMember {
		handoverUntil = h.now().Add(time.Duration(serverDialHandoverWindow.Load()))
	}
	ok := h.reconnectServerDialFrom(ctx, nodes, handoverUntil)
	wake := h.serverDial.wakeCh()
	for {
		wait := interval
		if ok {
			wait = h.nextServerDialWait(interval)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
			ok = h.reconnectServerDialFrom(ctx, nodes, handoverUntil)
		case <-timer.C:
			ok = h.reconnectServerDialFrom(ctx, nodes, handoverUntil)
		}
	}
}

// ServerDialNodes lists the registered nodes that listen for server_dial
// (store.Store.ServerDialNodesContext).
type ServerDialNodes func(ctx context.Context) ([]store.Node, error)

// reconnectServerDial is one pass over the nodes the hub's store lists.
func (h *Hub) reconnectServerDial(ctx context.Context) {
	h.reconnectServerDialFrom(ctx, h.store.ServerDialNodesContext, time.Time{})
}

func (h *Hub) reconnectServerDialFrom(ctx context.Context, list ServerDialNodes, handoverUntil time.Time) bool {
	if ctx.Err() != nil || !h.serverDialAllowed() {
		return false
	}
	// The owner's context bounds discovery: a member that lost database
	// quorum must still stop this loop when its business generation ends.
	nodes, err := list(ctx)
	if err != nil {
		h.log.Warn("list server_dial nodes failed", "err", err)
		return false
	}
	present := make(map[string]struct{}, len(nodes))
	for i := range nodes {
		present[nodes[i].UUID] = struct{}{}
	}
	h.reconnectMu.Lock()
	for uuid := range h.reconnect {
		if _, exists := present[uuid]; !exists {
			delete(h.reconnect, uuid)
		}
	}
	h.reconnectMu.Unlock()
	for i := range nodes {
		if ctx.Err() != nil || !h.serverDialAllowed() {
			return false
		}
		_ = h.reconnectServerDialNode(ctx, &nodes[i], false, handoverUntil)
	}
	return true
}

// nextServerDialWait bounds the sleep before the next pass to the earliest
// pending backoff deadline in h.reconnect (when sooner than interval), so a
// retry due at e.g. 5 s or 30.05 s fires on schedule rather than slipping by
// another full ticker interval.
func (h *Hub) nextServerDialWait(interval time.Duration) time.Duration {
	wait := interval
	now := h.now()
	h.reconnectMu.Lock()
	defer h.reconnectMu.Unlock()
	for _, state := range h.reconnect {
		if state.next.IsZero() {
			continue
		}
		d := state.next.Sub(now)
		if d <= 0 {
			d = serverDialOverdueWake
		}
		if d < wait {
			wait = d
		}
	}
	return wait
}

func serverDialReconnectDelay(failures int) time.Duration {
	return backoff.Exponential(failures, 10*time.Second, 3, 5*time.Minute)
}

// ResetServerDialBackoff follows an operator or recovery updating the
// endpoint. Keep a healthy ctrl session, but interrupt obsolete dials and
// the data lane it owns. A reset for the same address still joins a dial.
func (h *Hub) ResetServerDialBackoff(uuid string) {
	h.reconnectMu.Lock()
	delete(h.reconnect, uuid)
	attempt := h.reconnectAttempts[uuid]
	if attempt != nil {
		attempt.reset = true
	}
	h.reconnectMu.Unlock()

	s := h.session(uuid)
	var data *serverDialTarget
	if s != nil {
		s.dataMu.Lock()
		data = s.dataDial
		s.dataMu.Unlock()
	}
	// Snapshot the attempts before reading the store. Never cancel a
	// successor based on a lookup that may have raced another update.
	if attempt == nil && s == nil {
		h.WakeServerDialReconnect()
	}
	if attempt == nil && data == nil {
		return
	}
	addr, _, err := h.store.ServerDialEndpoint(context.Background(), uuid)
	if attempt != nil {
		h.reconnectMu.Lock()
		if err != nil || attempt.addr != addr {
			attempt.cancel()
		}
		h.reconnectMu.Unlock()
	}
	if data != nil {
		s.dataMu.Lock()
		if err != nil || data.addr != addr {
			data.cancel()
		}
		s.dataMu.Unlock()
	}
}

// ServerDialRecoveryReady lets the SSH recovery layer wait until the cheaper
// reverse-dial path has reached its maximum backoff tier.
func (h *Hub) ServerDialRecoveryReady(uuid string) bool {
	h.reconnectMu.Lock()
	defer h.reconnectMu.Unlock()
	state, ok := h.reconnect[uuid]
	return ok && serverDialReconnectDelay(state.failures) >= 5*time.Minute
}
