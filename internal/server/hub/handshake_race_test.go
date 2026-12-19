package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/proto"
)

type rpcEchoHandlers struct {
	noopHandlers
}

func (rpcEchoHandlers) OnRPC(_ context.Context, method string, _ json.RawMessage) (any, error) {
	return map[string]string{"method": method}, nil
}

// Reproduces the GWKS-915 / GWKS-952 / GWKS-894 registration race:
// Session.handshake registers s in h.sessions before writing Registered and
// server Hello (so an incoming data lane can match s.sessionID). While
// register fences the previous session's reports or persists node state on
// slow storage, concurrent RPCs (CallNode) and pushes see s in h.sessions.
// Before gating post-handshake sends behind handshakeDone, those writes wrote
// rpc.req ahead of Registered on the ctrl stream, making the agent fail
// wait_registered with "handshake: expected hello, got rpc.req" and close its
// WebSocket, which surfaced on the leader as repeated
// "relayed agent session failed: stream reset: connection closed: EOF" or
// same-millisecond session_closed + push initial state failed.
func TestHandshakeDoesNotInterleaveRPCBeforeRegisteredAndHello(t *testing.T) {
	for _, viaRelay := range []bool{true, false} {
		name := "direct_ws"
		if viaRelay {
			name = "in_process_relay"
		}
		t.Run(name, func(t *testing.T) {
			var logBuf bytes.Buffer
			var logMu sync.Mutex
			h := newTestHub(t)
			h.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, nil))
			uuid, token := newTestNode(t, h.store)

			var srv *httptest.Server
			if viaRelay {
				attach := func(_ context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
					return h.RelayInProcess(lane, sessionID, remote), 1, true, nil
				}
				relay := NewAgentRelay(h.log, attach, func() (uint64, bool) { return 1, true })
				srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("lane") == proto.LaneData {
						h.ServeWS(w, r)
						return
					}
					relay.ServeWS(w, r, r.RemoteAddr)
				}))
				t.Cleanup(func() { relay.Close(); srv.Close() })
			} else {
				srv = httptest.NewServer(http.HandlerFunc(h.ServeWS))
				t.Cleanup(srv.Close)
			}
			// Registered last so LIFO cleanup stops hub sessions (including
			// retiring data lanes) before httptest.Server.Close waits for handlers.
			t.Cleanup(h.StopSessions)

			// First session establishes a live entry whose reportMu we can hold
			// to pause the replacement's register() right after h.sessions[uuid]
			// is published and before Registered/Hello are written.
			firstCtx, stopFirst := context.WithCancel(context.Background())
			defer stopFirst()
			firstReg := make(chan struct{}, 1)
			firstConn := agentconn.New(
				agentconn.Credentials{ServerURL: srv.URL, NodeToken: token, DataLane: true},
				func(string, string) error {
					select {
					case firstReg <- struct{}{}:
					default:
					}
					return nil
				},
				rpcEchoHandlers{},
				emptyProber{},
				slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &bytes.Buffer{}}, nil)),
			)
			go func() { _ = firstConn.Run(firstCtx) }()
			select {
			case <-firstReg:
			case <-time.After(10 * time.Second):
				t.Fatal("first agent never registered")
			}
			old := h.session(uuid)
			if old == nil {
				t.Fatal("first session missing from hub")
			}
			waitFor(t, 10*time.Second, func() bool { return h.InitialStateSettled(uuid) }, "first session initial state push")

			// Pause the replacement inside h.register(newSess) at old.fenceReports().
			old.reportMu.Lock()

			secondCtx, stopSecond := context.WithCancel(context.Background())
			defer stopSecond()
			secondReg := make(chan struct{}, 1)
			secondErr := make(chan error, 1)
			secondConn := agentconn.New(
				agentconn.Credentials{ServerURL: srv.URL, NodeToken: token, DataLane: true},
				func(string, string) error {
					select {
					case secondReg <- struct{}{}:
					default:
					}
					return nil
				},
				rpcEchoHandlers{},
				emptyProber{},
				slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &bytes.Buffer{}}, nil)),
			)
			go func() { secondErr <- secondConn.Run(secondCtx) }()

			// Wait until the replacement session is published in h.sessions[uuid]
			// while still blocked in h.register(newSess) before sending Registered.
			waitFor(t, 10*time.Second, func() bool {
				cur := h.session(uuid)
				return cur != nil && cur != old
			}, "replacement session to be published in hub.sessions")
			replacement := h.session(uuid)

			// Hammer the half-registered session with concurrent RPCs and an
			// RPC whose context expires before registration completes.
			shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer shortCancel()
			if _, err := h.CallNode(shortCtx, uuid, "status.short", nil); !errors.Is(err, context.DeadlineExceeded) {
				old.reportMu.Unlock()
				t.Fatalf("short-context CallNode during handshake = %v, want context.DeadlineExceeded", err)
			}

			const rpcs = 6
			rpcErrs := make(chan error, rpcs)
			for i := range rpcs {
				go func(idx int) {
					callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					raw, err := h.CallNode(callCtx, uuid, "status.probe", map[string]int{"i": idx})
					if err != nil {
						rpcErrs <- err
						return
					}
					if !strings.Contains(string(raw), `"status.probe"`) {
						rpcErrs <- errors.New("unexpected rpc response: " + string(raw))
						return
					}
					rpcErrs <- nil
				}(i)
			}

			// Give concurrent RPC goroutines time to enter waitHandshake while
			// register is still paused.
			time.Sleep(50 * time.Millisecond)

			// Release register: Registered + server Hello must arrive first,
			// followed by all queued RPCs.
			old.reportMu.Unlock()
			stopFirst()

			select {
			case <-secondReg:
			case err := <-secondErr:
				t.Fatalf("replacement agent failed before registering: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("replacement agent never registered")
			}

			for i := range rpcs {
				select {
				case err := <-rpcErrs:
					if err != nil {
						t.Fatalf("concurrent CallNode %d failed: %v", i, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("concurrent CallNode %d timed out", i)
				}
			}
			if cur := h.session(uuid); cur != replacement {
				t.Fatalf("current session changed after handshake: got %p, want %p", cur, replacement)
			}
			select {
			case err := <-secondErr:
				t.Fatalf("replacement agent disconnected unexpectedly: %v", err)
			default:
			}
			stopSecond()

			logMu.Lock()
			logs := logBuf.String()
			logMu.Unlock()
			if strings.Contains(logs, "stream reset") || strings.Contains(logs, "connection closed: EOF") {
				t.Fatalf("unexpected handshake EOF/reset failure logged:\n%s", logs)
			}
		})
	}
}

// A connection whose yamux session already closed while token lookup or
// handshake persistence was stalled must not call register() and evict a live
// session.
func TestHandshakeAbortsWhenTransportClosesBeforeRegistration(t *testing.T) {
	h := newTestHub(t)
	t.Cleanup(h.StopSessions)
	uuid, token := newTestNode(t, h.store)

	live := &Session{hub: h, NodeUUID: uuid, sessionID: "live-sess", closed: make(chan struct{}), initialPushDone: make(chan struct{})}
	h.mu.Lock()
	h.sessions[uuid] = live
	h.mu.Unlock()

	clientPipe, serverPipe := net.Pipe()
	t.Cleanup(func() { _ = clientPipe.Close(); _ = serverPipe.Close() })
	clientSess, err := yamux.Client(clientPipe, laneYamuxConfig(proto.LaneCtrl, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	serverSess, err := yamux.Server(serverPipe, laneYamuxConfig(proto.LaneCtrl, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clientSess.Close(); _ = serverSess.Close() })

	helloPayload, err := json.Marshal(proto.Hello{ProtoMin: proto.ProtoMin, ProtoMax: proto.ProtoMax, NodeToken: token})
	if err != nil {
		t.Fatal(err)
	}
	helloLine, err := json.Marshal(proto.Envelope{
		T: proto.THello,
		D: helloPayload,
	})
	if err != nil {
		t.Fatal(err)
	}
	helloLine = append(helloLine, '\n')

	// Close the transport before handshake() runs while feeding the already-
	// buffered hello line via bytes.NewReader so dec.Decode succeeds and the
	// post-decode closed-transport guard is exercised deterministically.
	_ = clientSess.Close()
	waitFor(t, 5*time.Second, serverSess.IsClosed, "server yamux session to observe close")

	dead := newSession(h, serverSess, nopRWC{Reader: bytes.NewReader(helloLine)}, "127.0.0.1:1234")
	dead.sessionID = "dead-sess"
	if err := dead.handshake(); err == nil {
		t.Fatal("handshake succeeded on an already-closed yamux session")
	}
	if cur := h.session(uuid); cur != live {
		t.Fatalf("closed handshake replaced live session: got %v, want %v", cur, live)
	}
	if live.isClosed() {
		t.Fatal("live session was ended by a dead handshake")
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type nopRWC struct{ *bytes.Reader }

func (nopRWC) Write(p []byte) (int, error) { return len(p), nil }
func (nopRWC) Close() error                { return nil }
