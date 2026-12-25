package conn

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// tcpBlackHole proxies TCP traffic between a client and target until cut is
// toggled true, after which bytes in both directions are dropped silently
// (no FIN, no RST) — modeling a co-located agent's VIP->VIP TCP connection
// after keepalived removes the VIP from its host (GWKS-980).
type tcpBlackHole struct {
	ln     net.Listener
	target string
	cut    atomic.Bool
	mu     sync.Mutex
	conns  []net.Conn
}

func newTCPBlackHole(t *testing.T, target string) *tcpBlackHole {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &tcpBlackHole{ln: ln, target: target}
	t.Cleanup(func() {
		_ = ln.Close()
		b.mu.Lock()
		for _, c := range b.conns {
			_ = c.Close()
		}
		b.mu.Unlock()
	})
	go b.acceptLoop()
	return b
}

func (b *tcpBlackHole) addr() string { return b.ln.Addr().String() }

func (b *tcpBlackHole) acceptLoop() {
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
}

func (b *tcpBlackHole) pipe(src, dst net.Conn) {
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

func withShortCtrlLiveness(t *testing.T, interval, timeout time.Duration) {
	t.Helper()
	oldInterval := ctrlLivenessPingInterval.Swap(int64(interval))
	oldTimeout := ctrlLivenessPingTimeout.Swap(int64(timeout))
	t.Cleanup(func() {
		ctrlLivenessPingInterval.Store(oldInterval)
		ctrlLivenessPingTimeout.Store(oldTimeout)
	})
}

func TestCtrlLivenessDefaultsBoundSilentBlackholeAndPreserveDirectLaneWindow(t *testing.T) {
	interval := time.Duration(ctrlLivenessPingInterval.Load())
	timeout := time.Duration(ctrlLivenessPingTimeout.Load())
	if interval != time.Second || timeout != 5*time.Second {
		t.Fatalf("ctrl liveness defaults = (%s, %s), want (1s, 5s)", interval, timeout)
	}
	// Strictly above ADR 0110 decision 10.8's 4 s direct data-lane bound so a
	// transient cut that heals after data.lane_lost preserves the ctrl session,
	// while still detecting persistent VIP blackholes in <= 6 s (vs 30-45 s).
	if timeout <= 4*time.Second {
		t.Fatalf("ctrl liveness timeout %s must exceed decision 10.8's 4s direct data-lane window", timeout)
	}
	if interval+timeout > 6*time.Second {
		t.Fatalf("worst-case ctrl silence detection %s exceeds 6s", interval+timeout)
	}
}

// GWKS-980: when a co-located agent's dedicated lane=ctrl connection to a
// cluster member (advertising proto.CapCtrlLiveness) is silently blackholed
// after VIP drift (no FIN/RST), watchCtrlLiveness detects the unanswered ping
// and ends Run promptly so the agent reconnects to the new VIP holder within
// seconds instead of waiting 30-45 s for yamux keepalive.
func TestCtrlLivenessDetectsBlackholedControlLanePromptly(t *testing.T) {
	withShortCtrlLiveness(t, 40*time.Millisecond, 120*time.Millisecond)

	srv := &laneTestServer{
		sessionID: "sess-vip-drift",
		caps:      []string{proto.CapCtrlLiveness},
	}
	ts := httptest.NewServer(http.HandlerFunc(srv.handle))
	defer ts.Close()

	hole := newTCPBlackHole(t, ts.Listener.Addr().String())
	registered := make(chan struct{}, 1)
	c := New(Credentials{
		ServerURL: "http://" + hole.addr(),
		NodeUUID:  "node-colocated",
		NodeToken: "tok",
		DataLane:  true,
	}, func(string, string) error {
		select {
		case registered <- struct{}{}:
		default:
		}
		return nil
	}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	select {
	case <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("agent never registered")
	}

	// While healthy, multiple ping intervals pass without dropping ctrl.
	select {
	case err := <-done:
		t.Fatalf("healthy ctrl connection ended unexpectedly: %v", err)
	case <-time.After(250 * time.Millisecond):
	}

	// Silently blackhole both directions (no FIN/RST), as on VIP removal for a
	// co-located agent.
	cutAt := time.Now()
	hole.cut.Store(true)

	select {
	case err := <-done:
		if !errors.Is(err, errCtrlLivenessTimeout) {
			t.Fatalf("Run error = %v, want errCtrlLivenessTimeout", err)
		}
		if got := connectionReason(err); got != "timeout" {
			t.Fatalf("connectionReason(err) = %q, want timeout", got)
		}
		if elapsed := time.Since(cutAt); elapsed > 2*time.Second {
			t.Fatalf("blackholed ctrl took %s to end, want < 2s", elapsed.Round(time.Millisecond))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blackholed lane=ctrl connection did not end via ctrl liveness timeout")
	}
}

// watchCtrlLiveness must only run on cluster-member dual-lane agent_dial
// sessions. Single servers (without proto.CapCtrlLiveness), legacy single-lane
// fallbacks (empty SessionID), and explicit single-lane connections must stay
// on standard yamux keepalive.
func TestCtrlLivenessSkippedOutsideClusterDualLaneAgentDial(t *testing.T) {
	cases := []struct {
		name      string
		dataLane  bool
		sessionID string
		caps      []string
	}{
		{
			name:      "single server without CapCtrlLiveness",
			dataLane:  true,
			sessionID: "sess-single-server",
			caps:      nil,
		},
		{
			name:      "legacy single-lane fallback with empty sessionID",
			dataLane:  true,
			sessionID: "",
			caps:      []string{proto.CapCtrlLiveness},
		},
		{
			name:      "explicit single-lane connection",
			dataLane:  false,
			sessionID: "",
			caps:      []string{proto.CapCtrlLiveness},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withShortCtrlLiveness(t, 30*time.Millisecond, 90*time.Millisecond)

			srv := &laneTestServer{sessionID: tc.sessionID, caps: tc.caps}
			ts := httptest.NewServer(http.HandlerFunc(srv.handle))
			defer ts.Close()

			hole := newTCPBlackHole(t, ts.Listener.Addr().String())
			registered := make(chan struct{}, 1)
			c := New(Credentials{
				ServerURL: "http://" + hole.addr(),
				NodeUUID:  "node-skipped",
				NodeToken: "tok",
				DataLane:  tc.dataLane,
			}, func(string, string) error {
				select {
				case registered <- struct{}{}:
				default:
				}
				return nil
			}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.Run(ctx) }()

			select {
			case <-registered:
			case <-time.After(5 * time.Second):
				t.Fatal("agent never registered")
			}

			hole.cut.Store(true)
			select {
			case err := <-done:
				t.Fatalf("%s ended early (%v); watchCtrlLiveness must not run", tc.name, err)
			case <-time.After(300 * time.Millisecond):
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s Run did not exit on cancel", tc.name)
			}
		})
	}
}

// server_dial sessions with proof.Lane == proto.LaneCtrl must not start
// watchCtrlLiveness even when the server advertises proto.CapCtrlLiveness:
// server_dial has no VIP and the server owns reconnection.
func TestCtrlLivenessSkippedForServerDialControlLane(t *testing.T) {
	withShortCtrlLiveness(t, 30*time.Millisecond, 90*time.Millisecond)

	// Minimal raw TCP server speaking the server_dial ctrl yamux handshake
	// and advertising proto.CapCtrlLiveness.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		ysess, err := yamux.Server(conn, laneYamuxConfig(proto.LaneCtrl, io.Discard), nil)
		if err != nil {
			return
		}
		defer ysess.Close()
		stream, err := ysess.AcceptStream()
		if err != nil {
			return
		}
		dec := json.NewDecoder(bufio.NewReader(stream))
		var hdr proto.StreamHeader
		if err := dec.Decode(&hdr); err != nil {
			return
		}
		var env proto.Envelope
		if err := dec.Decode(&env); err != nil {
			return
		}
		writeEnv := func(typ string, d any) {
			raw, _ := json.Marshal(d)
			line, _ := json.Marshal(proto.Envelope{T: typ, D: raw})
			_, _ = stream.Write(append(line, '\n'))
		}
		writeEnv(proto.TRegistered, proto.Registered{NodeUUID: "node-sd", SessionID: "sess-sd"})
		writeEnv(proto.THello, proto.Hello{
			ProtoMin: proto.ProtoMin,
			ProtoMax: proto.ProtoMax,
			Version:  "test",
			Caps:     []string{proto.CapCtrlLiveness},
		})
		<-ysess.CloseChan()
	}()

	hole := newTCPBlackHole(t, ln.Addr().String())
	raw, err := net.Dial("tcp", hole.addr())
	if err != nil {
		t.Fatal(err)
	}

	registered := make(chan struct{}, 1)
	c := New(Credentials{
		NodeUUID:    "node-sd",
		NodeToken:   "tok",
		ConnectMode: "server_dial",
		DataLane:    true,
	}, func(string, string) error {
		select {
		case registered <- struct{}{}:
		default:
		}
		return nil
	}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.runAcceptedControl(ctx, raw, proto.ServerDialProof{Lane: proto.LaneCtrl})
	}()

	select {
	case <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("server_dial agent never registered")
	}

	hole.cut.Store(true)
	select {
	case err := <-done:
		t.Fatalf("server_dial ctrl ended early (%v); watchCtrlLiveness must not run for server_dial", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	_ = raw.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("server_dial runAcceptedControl did not exit on cancel")
	}
}
