package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func newServerDialReconnectNode(t *testing.T) (*Hub, *store.Node, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, token, err := st.CreateNodePending("reconnect-test", agentconf.ServerDial)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeState(node.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeState(node.UUID, store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	h := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Registered after Close, so this runs first. Callers register the peer
	// shutdown even later, and that runs before the store goes away.
	t.Cleanup(h.waitSessionWork)
	return h, node, token
}

func listenForReconnect(t *testing.T, h *Hub, node *store.Node) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	node.ServerDialAddress = ln.Addr().String()
	if err := h.store.SetNodeServerDialAddress(node.UUID, node.ServerDialAddress); err != nil {
		t.Fatal(err)
	}
	return ln
}

func serveReconnectAgent(t *testing.T, ln net.Listener, node *store.Node, token string, gate <-chan struct{}, accepted chan<- struct{}) *atomic.Int32 {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var count atomic.Int32
	var sessions sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			sessions.Add(1)
			go func() {
				defer sessions.Done()
				defer conn.Close()
				if accepted != nil {
					select {
					case accepted <- struct{}{}:
					case <-ctx.Done():
						return
					}
				}
				if gate != nil {
					select {
					case <-gate:
					case <-ctx.Done():
						return
					}
				}
				c := agentconn.New(agentconn.Credentials{
					NodeUUID: node.UUID, NodeToken: token, ConnectMode: agentconf.ServerDial,
				}, nil, noopHandlers{}, emptyProber{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
				_ = c.RunAccepted(ctx, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
		sessions.Wait()
	})
	return &count
}

func TestManualServerDialReconnectBypassesBackoffAndKeepsSession(t *testing.T) {
	h, node, token := newServerDialReconnectNode(t)
	ln := listenForReconnect(t, h, node)
	count := serveReconnectAgent(t, ln, node, token, nil, nil)
	h.reconnect[node.UUID] = reconnectState{failures: 5, next: time.Now().Add(time.Hour)}
	h.reconnectServerDial(context.Background())
	if h.Online(node.UUID) || count.Load() != 0 {
		t.Fatal("automatic reconnect ignored backoff")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.ReconnectServerDial(ctx, node.UUID); err != nil {
		t.Fatal(err)
	}
	cancel()
	session := h.session(node.UUID)
	if session == nil {
		t.Fatal("manual reconnect did not establish a session")
	}
	if _, err := session.ysess.Ping(); err != nil {
		t.Fatalf("request cancellation closed the established connection: %v", err)
	}
	if err := h.ReconnectServerDial(context.Background(), node.UUID); err != nil {
		t.Fatal(err)
	}
	if count.Load() != 1 || h.session(node.UUID) != session {
		t.Fatal("an online node was connected again")
	}
	updated, err := h.store.NodeByUUID(node.UUID)
	if err != nil || updated.State != store.NodeStateOnline || updated.RecoveryPhase != "" {
		t.Fatalf("successful session not persisted: node=%+v err=%v", updated, err)
	}
	h.reconnectMu.Lock()
	_, waiting := h.reconnect[node.UUID]
	h.reconnectMu.Unlock()
	if waiting {
		t.Fatal("successful reconnect retained backoff")
	}
}

type reconnectWaitContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *reconnectWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestManualServerDialReconnectJoinsAutomaticAttempt(t *testing.T) {
	h, node, token := newServerDialReconnectNode(t)
	ln := listenForReconnect(t, h, node)
	gate, accepted := make(chan struct{}), make(chan struct{}, 1)
	count := serveReconnectAgent(t, ln, node, token, gate, accepted)
	automatic := make(chan struct{})
	go func() { h.reconnectServerDial(context.Background()); close(automatic) }()
	select {
	case <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("automatic reconnect did not start")
	}
	h.ResetServerDialBackoff(node.UUID)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := &reconnectWaitContext{Context: ctx, entered: make(chan struct{})}
	manual := make(chan error, 1)
	go func() { manual <- h.ReconnectServerDial(waiting, node.UUID) }()
	select {
	case <-waiting.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("manual reconnect did not join the current attempt")
	}
	close(gate)
	select {
	case err := <-manual:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("manual reconnect did not finish")
	}
	<-automatic
	if count.Load() != 1 || !h.Online(node.UUID) {
		t.Fatalf("concurrent callers opened %d connections, online=%v", count.Load(), h.Online(node.UUID))
	}
}

func TestServerDialReconnectCancellationCoversHandshake(t *testing.T) {
	for _, stage := range []string{"authentication", "yamux"} {
		t.Run(stage, func(t *testing.T) {
			h, node, _ := newServerDialReconnectNode(t)
			ln := listenForReconnect(t, h, node)
			ready, peerDone := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(peerDone)
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				if stage == "yamux" {
					// A real agent's nonce: 32 random bytes in hex. The server
					// refuses to sign any other shape.
					_ = json.NewEncoder(conn).Encode(proto.ServerDialChallenge{NodeUUID: node.UUID, Nonce: strings.Repeat("5a", 32)})
					var proof proto.ServerDialProof
					if err := json.NewDecoder(conn).Decode(&proof); err != nil {
						return
					}
				}
				close(ready)
				_, _ = io.Copy(io.Discard, conn)
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- h.ReconnectServerDial(ctx, node.UUID) }()
			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("connection did not reach the stalled stage")
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled reconnect returned %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("cancellation did not interrupt the handshake")
			}
			<-peerDone
			if h.Online(node.UUID) {
				t.Fatal("incomplete handshake marked the node online")
			}
		})
	}
}

func TestManualServerDialReconnectRejectsWrongTokenAndBacksOff(t *testing.T) {
	h, node, _ := newServerDialReconnectNode(t)
	ln := listenForReconnect(t, h, node)
	count := serveReconnectAgent(t, ln, node, "different-node-token", nil, nil)
	if err := h.ReconnectServerDial(context.Background(), node.UUID); err == nil {
		t.Fatal("incorrect credentials established a session")
	}
	if h.Online(node.UUID) {
		t.Fatal("failed authentication marked the node online")
	}
	h.reconnectMu.Lock()
	state := h.reconnect[node.UUID]
	h.reconnectMu.Unlock()
	if state.failures != 1 || !state.next.After(time.Now()) {
		t.Fatalf("failed reconnect lost retry policy: %+v", state)
	}
	h.reconnectServerDial(context.Background())
	if count.Load() != 1 {
		t.Fatal("automatic retry bypassed the failed manual attempt's backoff")
	}
}

// On a cluster member, RunServerDialReconnect caps retry delays during the
// term-start handover window and wakes on the backoff deadline rather than
// waiting out the 10 s interval, so a server_dial node temporarily held by the
// isolated former leader connects promptly once released instead of escalating
// to 10 s -> 30 s -> 90 s (GWKS-830). Once the handover window expires, an
// unreachable node climbs normal exponential backoff.
func TestClusterServerDialHandoverCapsRetryDelayAndWakesOnSchedule(t *testing.T) {
	prevWin := serverDialHandoverWindow.Swap(int64(3 * time.Second))
	prevMax := serverDialHandoverMaxDelay.Swap(int64(150 * time.Millisecond))
	t.Cleanup(func() {
		serverDialHandoverWindow.Store(prevWin)
		serverDialHandoverMaxDelay.Store(prevMax)
	})

	t.Run("retries within handover cap and connects once old leader releases", func(t *testing.T) {
		h, node, token := newServerDialReconnectNode(t)
		h.SetClusterMember()
		oldHub := New(h.store, slog.New(slog.NewTextHandler(io.Discard, nil)))
		t.Cleanup(oldHub.waitSessionWork)
		t.Cleanup(oldHub.StopSessions)
		t.Cleanup(h.StopSessions)

		ln := listenForReconnect(t, h, node)
		agentCtx, cancelAgent := context.WithCancel(context.Background())
		agentDone := make(chan struct{})
		go func() {
			defer close(agentDone)
			_ = agentconn.ServeServerDial(agentCtx, ln, func() *agentconn.Conn {
				return agentconn.New(agentconn.Credentials{
					NodeUUID: node.UUID, NodeToken: token, ConnectMode: agentconf.ServerDial,
				}, nil, noopHandlers{}, emptyProber{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			}, nil)
		}()
		t.Cleanup(func() { cancelAgent(); _ = ln.Close(); <-agentDone })

		// Old leader holds the server_dial session first.
		if err := oldHub.ReconnectServerDial(context.Background(), node.UUID); err != nil {
			t.Fatalf("old leader dial: %v", err)
		}
		if !oldHub.Online(node.UUID) {
			t.Fatal("old leader did not establish server_dial session")
		}

		// New leader starts RunServerDialReconnect with the production 10 s
		// interval while the old leader still holds the agent.
		runCtx, cancelRun := context.WithCancel(context.Background())
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			h.RunServerDialReconnect(runCtx, 10*time.Second, h.store.ServerDialNodesContext)
		}()
		t.Cleanup(func() { cancelRun(); <-runDone })

		// Wait until at least one handover retry has been scheduled (failures
		// must stay 0 during the handover window and next must be within cap).
		deadline := time.Now().Add(3 * time.Second)
		for {
			h.reconnectMu.Lock()
			state, ok := h.reconnect[node.UUID]
			h.reconnectMu.Unlock()
			if ok && !state.next.IsZero() {
				if state.failures != 0 {
					t.Fatalf("handover failure escalated backoff to failures=%d, want 0", state.failures)
				}
				if d := time.Until(state.next); d > 2*time.Duration(serverDialHandoverMaxDelay.Load()) {
					t.Fatalf("handover retry delay = %v, want <= %v", d, time.Duration(serverDialHandoverMaxDelay.Load()))
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("new leader never recorded a handover retry while old leader held the node")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Old leader drops its session; new leader must reconnect promptly
		// (well under the 10 s interval).
		releasedAt := time.Now()
		oldHub.DropSessions()
		connectDeadline := releasedAt.Add(3 * time.Second)
		for !h.Online(node.UUID) {
			if time.Now().After(connectDeadline) {
				t.Fatalf("new leader did not reconnect server_dial node within 3 s of release (old online=%v)", oldHub.Online(node.UUID))
			}
			time.Sleep(15 * time.Millisecond)
		}
	})

	t.Run("past handover window climbs normal exponential backoff", func(t *testing.T) {
		h, node, _ := newServerDialReconnectNode(t)
		h.SetClusterMember()
		// Bind and immediately close a listener so TCP dials fail quickly.
		ln := listenForReconnect(t, h, node)
		_ = ln.Close()

		now := time.Now()
		h.now = func() time.Time { return now }
		handoverUntil := now.Add(time.Second)

		// Inside handover: failures stay 0, next = now + handoverMaxDelay.
		_ = h.reconnectServerDialNode(context.Background(), node, false, handoverUntil)
		h.reconnectMu.Lock()
		st1 := h.reconnect[node.UUID]
		h.reconnectMu.Unlock()
		if st1.failures != 0 || st1.next.Sub(now) != time.Duration(serverDialHandoverMaxDelay.Load()) {
			t.Fatalf("inside handover = %+v (delta %v), want failures=0 delta=%v", st1, st1.next.Sub(now), time.Duration(serverDialHandoverMaxDelay.Load()))
		}

		// Past handover: failures increment and follow 10 s -> 30 s backoff.
		now = handoverUntil.Add(time.Second)
		_ = h.reconnectServerDialNode(context.Background(), node, false, handoverUntil)
		h.reconnectMu.Lock()
		st2 := h.reconnect[node.UUID]
		h.reconnectMu.Unlock()
		if st2.failures != 1 || st2.next.Sub(now) != 10*time.Second {
			t.Fatalf("first post-handover failure = %+v (delta %v), want failures=1 delta=10s", st2, st2.next.Sub(now))
		}
		now = st2.next
		_ = h.reconnectServerDialNode(context.Background(), node, false, handoverUntil)
		h.reconnectMu.Lock()
		st3 := h.reconnect[node.UUID]
		h.reconnectMu.Unlock()
		if st3.failures != 2 || st3.next.Sub(now) != 30*time.Second {
			t.Fatalf("second post-handover failure = %+v (delta %v), want failures=2 delta=30s", st3, st3.next.Sub(now))
		}
	})

	t.Run("overdue retry wakes on small floor rather than slipping a full interval", func(t *testing.T) {
		h, node, _ := newServerDialReconnectNode(t)
		now := time.Now()
		h.now = func() time.Time { return now }
		h.reconnectMu.Lock()
		h.reconnect[node.UUID] = reconnectState{failures: 1, next: now.Add(-500 * time.Millisecond)}
		h.reconnectMu.Unlock()
		if got := h.nextServerDialWait(10 * time.Second); got != serverDialOverdueWake {
			t.Fatalf("nextServerDialWait(10s) for overdue retry = %v, want %v", got, serverDialOverdueWake)
		}
		if got := h.nextServerDialWait(20 * time.Millisecond); got != 20*time.Millisecond {
			t.Fatalf("nextServerDialWait(20ms) for overdue retry = %v, want 20ms (bounded by interval)", got)
		}
	})
}

// Once a cluster member loses leadership, reverse server_dial must neither
// start a new redial nor finish an in-flight dial and register an agent on the
// non-leader before leader-only workers finish stopping (GWKS-818).
func TestServerDialStopsAndNeverRegistersAfterLeadershipLost(t *testing.T) {
	t.Run("stepped-down member does not redial before worker stops and wakes when leadership returns", func(t *testing.T) {
		h, node, secret := newServerDialReconnectNode(t)
		h.SetClusterMember()
		var leads atomic.Bool
		leads.Store(false)
		h.SetServerDialAllowed(leads.Load)

		ln := listenForReconnect(t, h, node)
		accepted := serveReconnectAgent(t, ln, node, secret, nil, nil)

		// RunServerDialReconnect is still running (simulating the gap before
		// the leader supervisor cancels it), with a fast interval so it would
		// dial repeatedly if not gated.
		runCtx, cancelRun := context.WithCancel(t.Context())
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			h.RunServerDialReconnect(runCtx, 20*time.Millisecond, h.store.ServerDialNodesContext)
		}()
		t.Cleanup(func() { cancelRun(); <-runDone })

		time.Sleep(120 * time.Millisecond)
		if got := accepted.Load(); got != 0 || h.Online(node.UUID) {
			t.Fatalf("stepped-down member dialed %d times (online=%v), want 0 dials and offline", got, h.Online(node.UUID))
		}

		// Regaining leadership + WakeServerDialReconnect dials immediately.
		leads.Store(true)
		h.WakeServerDialReconnect()
		deadline := time.Now().Add(3 * time.Second)
		for !h.Online(node.UUID) {
			if time.Now().After(deadline) {
				t.Fatal("leader did not reconnect server_dial node after WakeServerDialReconnect")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("in-flight dial cancelled on step-down never registers agent", func(t *testing.T) {
		h, node, secret := newServerDialReconnectNode(t)
		var leads atomic.Bool
		leads.Store(true)
		h.SetServerDialAllowed(leads.Load)

		ln := listenForReconnect(t, h, node)
		dialEntered := make(chan struct{}, 1)
		release := make(chan struct{})
		serveReconnectAgent(t, ln, node, secret, release, dialEntered)

		errCh := make(chan error, 1)
		go func() {
			errCh <- h.reconnectServerDialNode(t.Context(), node, false, time.Time{})
		}()

		select {
		case <-dialEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight dial never reached agent listener")
		}
		// Member steps down while the dial is waiting on the challenge/auth.
		leads.Store(false)
		h.DropSessions()
		close(release)

		select {
		case err := <-errCh:
			if !errors.Is(err, errServerDialNotLeader) {
				t.Fatalf("in-flight server_dial err = %v, want %v", err, errServerDialNotLeader)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight server_dial did not abort after DropSessions")
		}
		if h.Online(node.UUID) || h.SessionCount() != 0 {
			t.Fatalf("stepped-down member registered agent session: online=%v sessions=%d", h.Online(node.UUID), h.SessionCount())
		}
		h.reconnectMu.Lock()
		_, hasBackoff := h.reconnect[node.UUID]
		h.reconnectMu.Unlock()
		if hasBackoff {
			t.Fatal("step-down cancellation recorded spurious server_dial backoff")
		}
	})
}
