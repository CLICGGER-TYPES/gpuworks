package hub

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ErrSessionsStopped is returned when the hub has stopped admitting session work.
var ErrSessionsStopped = errors.New("agent sessions are stopped")

var errSessionsStopped = ErrSessionsStopped

// refuseSessionsStopped answers an agent connect that arrives once this hub
// stopped taking sessions: the process or the business generation that
// admitted it is stopping. A restart, the next generation or another member
// serves soon, so the answer says when to come back (proto.RefusalHeader).
func refuseSessionsStopped(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(proto.RefusalHeader, proto.RefusalStopping)
	w.Header().Set("Retry-After", strconv.Itoa(proto.ConnectRetryAfterSeconds))
	messages.WriteHTTPError(w, http.StatusServiceUnavailable, errSessionsStopped)
}

// sessionLifetime extends the existing work counter with an admission gate and
// cancellation. A node session exists only after authentication, so its table
// cannot account for a pending ctrl/data handshake or outbound Dial.
type sessionLifetime struct {
	sync.WaitGroup
	mu        sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	stopped   chan struct{}
	startedAt time.Time
	// serverStopping is Hub.MarkStopping: the server process stops, so a
	// session whose connection ends from now on ends as stopping.
	serverStopping atomic.Bool
}

func (l *sessionLifetime) markStarted(now time.Time) {
	l.mu.Lock()
	l.startedAt = now
	l.mu.Unlock()
}

func (l *sessionLifetime) started() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.startedAt
}

func (l *sessionLifetime) begin() (context.Context, func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx == nil {
		l.ctx, l.cancel = context.WithCancel(context.Background())
	}
	if l.ctx.Err() != nil {
		return nil, nil, false
	}
	l.Add(1)
	return l.ctx, l.Done, true
}

func (l *sessionLifetime) start() {
	l.mu.Lock()
	done := l.stopped
	l.mu.Unlock()
	if done != nil {
		<-done
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.serverStopping.Store(false)
	if l.stopped == done && (l.ctx == nil || l.ctx.Err() != nil) {
		l.ctx, l.cancel = context.WithCancel(context.Background())
		l.stopped = nil
	}
}

func (l *sessionLifetime) stop() {
	l.mu.Lock()
	if done := l.stopped; done != nil {
		l.mu.Unlock()
		<-done
		return
	}
	l.stopped = make(chan struct{})
	done := l.stopped
	if l.ctx == nil {
		l.ctx, l.cancel = context.WithCancel(context.Background())
	}
	l.cancel()
	l.mu.Unlock()
	l.Wait()
	close(done)
}

// current returns the active session-epoch context, or nil before the first
// session starts. StopSessions cancels it immediately.
func (l *sessionLifetime) current() context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ctx
}

// withSessionEpoch derives a child of ctx that is also cancelled when
// StopSessions ends the current session epoch, so cleanup RPCs cannot stall
// shutdown after sessions begin stopping.
func (h *Hub) withSessionEpoch(ctx context.Context) (context.Context, func()) {
	if h == nil {
		return ctx, func() {}
	}
	epoch := h.sessionWork.current()
	if epoch == nil {
		return ctx, func() {}
	}
	c, cancel := context.WithCancel(ctx)
	if epoch.Err() != nil {
		cancel()
		return c, cancel
	}
	stop := context.AfterFunc(epoch, cancel)
	return c, func() {
		stop()
		cancel()
	}
}

// StartSessions reopens session admission after the previous StopSessions has
// drained, clears MarkStopping, and watches again the image transfers the
// previous run left in flight. The App calls it before serving a new Run.
func (h *Hub) StartSessions() {
	h.sessionWork.start()
	h.NoteObservationStart()
	if hooks := h.transferHooks.Load(); hooks != nil && hooks.OnStartSessions != nil {
		hooks.OnStartSessions()
	}
}

// NoteObservationStart records when this member began observing agent sessions
// (at server startup, business generation activation, or the beginning of a
// leadership term). Nodes still marked online in the store with an older
// last_seen_at — for instance after a cluster majority outage or an upgrade
// migration window — are treated as reconnecting for nodeRecentlyOnlineWindow
// from this moment (ADR 0147 decision 5).
func (h *Hub) NoteObservationStart() {
	h.sessionWork.markStarted(h.clusterNow())
	h.recent.clear()
}

// StopSessions refuses new connections, cancels even unauthenticated
// handshakes, and waits for all their store/ingest work before the App closes
// its stores. Parent connections register before doing work; their children
// register synchronously while a parent is still counted.
func (h *Hub) StopSessions() {
	h.sessionWork.stop()
	h.offline.ForgetAll()
}

// MarkStopping records that the server process is stopping, a restart or an
// upgrade included. From then on a session whose connection ends, whether the
// App closes it or the agent goes first, ends as stopping, which leaves the
// node's stored state as it is: the agent comes back to the next process, and
// until it does its deployments keep their last state (ADR 0074, 2026-12-04
// amendment; ADR 0110 decision 2). The App calls it before it closes any
// connection. StopSessions alone does not imply it: a business generation that
// closes on a member that keeps running ends its sessions as before.
func (h *Hub) MarkStopping() { h.sessionWork.serverStopping.Store(true) }
