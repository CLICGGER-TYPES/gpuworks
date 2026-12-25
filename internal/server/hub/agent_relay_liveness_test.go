package hub

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// agentLegBlackHole proxies TCP traffic between the agent and AgentRelay until
// cut is set, then silently drops bytes in both directions without FIN/RST —
// modeling a co-located agent after keepalived moves the VIP off the relaying
// member while that member's route to the leader stays healthy (GWKS-980).
type agentLegBlackHole struct {
	ln     net.Listener
	target string
	cut    atomic.Bool
	mu     sync.Mutex
	conns  []net.Conn
}

func newAgentLegBlackHole(t *testing.T, target string) *agentLegBlackHole {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &agentLegBlackHole{ln: ln, target: target}
	t.Cleanup(func() {
		_ = ln.Close()
		b.mu.Lock()
		for _, c := range b.conns {
			_ = c.Close()
		}
		b.mu.Unlock()
	})
	go func() {
		for {
			client, err := b.ln.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial("tcp", b.target)
			if err != nil {
				_ = client.Close()
				continue
			}
			b.mu.Lock()
			b.conns = append(b.conns, client, upstream)
			b.mu.Unlock()
			go b.pipe(client, upstream)
			go b.pipe(upstream, client)
		}
	}()
	return b
}

func (b *agentLegBlackHole) pipe(src, dst net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 && !b.cut.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if !b.cut.Load() {
				_ = dst.Close()
			}
			return
		}
	}
}

// GWKS-980: when a co-located agent's TCP socket to the old VIP holder F is
// silently blackholed after VIP drift while F's member-route connection to the
// leader stays completely healthy, F's AgentRelay must detect the silent
// agent-side ctrl yamux via watchAgentLiveness, close the relay, and tear down
// the leader's session within seconds instead of holding it alive for 30-40 s.
func TestAgentRelayClosesBlackholedAgentControlConnectionPromptly(t *testing.T) {
	oldInterval := livenessPingInterval.Swap(int64(40 * time.Millisecond))
	oldTimeout := livenessPingTimeout.Swap(int64(120 * time.Millisecond))
	t.Cleanup(func() {
		livenessPingInterval.Store(oldInterval)
		livenessPingTimeout.Store(oldTimeout)
	})

	h := newTestHub(t)
	h.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	node, token, err := h.store.CreateNodePending("vip-colocated-agent")
	if err != nil {
		t.Fatal(err)
	}
	uuid := node.UUID

	relay := NewAgentRelay(h.log, func(_ context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
		return h.RelayInProcess(lane, sessionID, remote), 1, true, nil
	}, func() (uint64, bool) { return 1, true })
	t.Cleanup(relay.Close)

	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay.ServeWS(w, r, r.RemoteAddr)
	}))
	t.Cleanup(entry.Close)

	hole := newAgentLegBlackHole(t, entry.Listener.Addr().String())

	// Raw agent client speaking lane=ctrl WebSocket + yamux (no client-side
	// liveness timeout, so this isolates the server AgentRelay side and also
	// proves older agents are cleaned up promptly on the leader).
	ws, _, err := websocket.Dial(t.Context(), "ws://"+hole.ln.Addr().String()+"/api/v1/agent/connect?lane=ctrl", nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(-1)
	nc := wsconn.WrapCloseNow(websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws.CloseNow)
	t.Cleanup(func() { _ = nc.Close() })

	ysess, err := yamux.Client(nc, laneYamuxConfig(proto.LaneCtrl, io.Discard), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ysess.Close() })

	ctrl, err := ysess.OpenStream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	hdr, _ := json.Marshal(proto.StreamHeader{Kind: proto.StreamCtrl})
	hello, _ := json.Marshal(proto.Envelope{
		T: proto.THello,
		D: mustJSON(t, proto.Hello{
			ProtoMin:  proto.ProtoMin,
			ProtoMax:  proto.ProtoMax,
			Version:   "test",
			NodeUUID:  uuid,
			NodeToken: token,
		}),
	})
	if _, err := ctrl.Write(append(append(hdr, '\n'), append(hello, '\n')...)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 5*time.Second, func() bool {
		return h.Online(uuid) && relay.Count() == 1
	}, "agent session to attach through relay")
	sess := h.session(uuid)
	if sess == nil {
		t.Fatal("leader holds no session for agent")
	}

	// While healthy, multiple ping intervals pass with the relay and leader
	// session remaining open.
	time.Sleep(250 * time.Millisecond)
	if sess.isClosed() || relay.Count() != 1 {
		t.Fatalf("healthy relayed session ended unexpectedly: closed=%v relayCount=%d", sess.isClosed(), relay.Count())
	}

	// Blackhole ONLY the agent <-> relay leg; relay <-> leader stays healthy.
	cutAt := time.Now()
	hole.cut.Store(true)

	waitFor(t, 2*time.Second, func() bool {
		return sess.isClosed() && relay.Count() == 0
	}, "AgentRelay to close blackholed agent ctrl and end leader session")

	if elapsed := time.Since(cutAt); elapsed > 2*time.Second {
		t.Fatalf("relay took %s to drop blackholed agent session, want < 2s", elapsed.Round(time.Millisecond))
	}
}

// GWKS-980: Hub.serverHello advertises proto.CapCtrlLiveness only on cluster
// members so single-server fleets remain on standard yamux keepalive.
func TestServerHelloAdvertisesCtrlLivenessOnlyOnClusterMember(t *testing.T) {
	single := newTestHub(t)
	if caps := single.serverHello().Caps; slices.Contains(caps, proto.CapCtrlLiveness) {
		t.Fatalf("single-server hello caps = %v, must not advertise %q", caps, proto.CapCtrlLiveness)
	}
	clustered := newTestHub(t)
	clustered.SetClusterMember()
	if caps := clustered.serverHello().Caps; !slices.Contains(caps, proto.CapCtrlLiveness) {
		t.Fatalf("cluster-member hello caps = %v, want %q", caps, proto.CapCtrlLiveness)
	}
}

// GWKS-980 end-to-end: an agent dials a VIP initially held by follower F
// (relaying to leader L). When the VIP drifts to follower G and the co-located
// agent's existing TCP socket to F is silently blackholed (no FIN/RST, while
// F->L stays healthy), F drops the dead relay and the agent detects the silent
// ctrl blackhole (1 s interval + 5 s timeout) and reconnects through G with a
// new attached session + data lane within ~5-6 s (instead of 30-45 s).
func TestVIPDriftBlackholeOnColocatedAgentReconnectsThroughNewHolderPromptly(t *testing.T) {
	c := newRouteCut(t)
	c.h.SetClusterMember()
	// Let the agent's real dials go through an agent-side blackhole proxy to F
	// before VIP drift, then switch new dials to G while blackholing F's leg.
	fProxy := newAgentLegBlackHole(t, c.entry.Listener.Addr().String())
	var dialToG atomic.Bool

	// TCP-level VIP switcher: dials before drift go through fProxy (blackholable
	// per-connection without closing the TCP socket); dials after drift go to
	// c.entry with via=G.
	vipLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var vipMu sync.Mutex
	var vipConns []net.Conn
	t.Cleanup(func() {
		_ = vipLn.Close()
		vipMu.Lock()
		for _, conn := range vipConns {
			_ = conn.Close()
		}
		vipMu.Unlock()
	})
	go func() {
		for {
			client, err := vipLn.Accept()
			if err != nil {
				return
			}
			target := fProxy.ln.Addr().String()
			if dialToG.Load() {
				target = c.entry.Listener.Addr().String()
			}
			upstream, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			vipMu.Lock()
			vipConns = append(vipConns, client, upstream)
			vipMu.Unlock()
			go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
			go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	agentDone := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-agentDone
	})
	go func() {
		defer close(agentDone)
		for ctx.Err() == nil {
			conn := agentconn.New(agentconn.Credentials{
				ServerURL: "http://" + vipLn.Addr().String(),
				NodeUUID:  c.uuid,
				NodeToken: c.token,
				DataLane:  true,
			}, nil, noopHandlers{}, emptyProber{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			_ = conn.Run(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()

	old, _ := c.session(nil)
	waitFor(t, 5*time.Second, func() bool { return c.f.relay.Count() == 1 }, "agent ctrl relayed through old VIP holder F")

	// VIP drifts from F to G: new dials reach G, existing TCP sockets through
	// fProxy are silently blackholed (no FIN, no RST), and F->L stays healthy.
	driftAt := time.Now()
	c.via.Store(c.g)
	dialToG.Store(true)
	fProxy.cut.Store(true)

	fresh, _ := c.session(old)
	took := time.Since(driftAt)
	if fresh.sessionID == old.sessionID {
		t.Fatal("agent kept the old session id after VIP drift")
	}
	// Production agent ctrl liveness defaults are 1 s interval + 5 s timeout
	// (<= 6 s detection, strictly above ADR 0110 decision 10.8's 4 s direct
	// data-lane window) + reconnect; allow 1 s scheduling headroom while
	// proving recovery stays far below the 30-45 s yamux keepalive regression.
	if took > 7*time.Second {
		t.Fatalf("co-located agent reconnected %s after VIP drift blackhole, want <= 7s", took.Round(time.Millisecond))
	}
	waitFor(t, 5*time.Second, func() bool { return c.f.relay.Count() == 0 && c.g.relay.Count() == 1 }, "old VIP holder F to drop dead relay and new holder G to hold the session")
}
