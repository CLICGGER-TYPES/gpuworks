package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	yamux "github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestStopSessionsDoesNotStallOnDirectImageCopyStopRPC(t *testing.T) {
	h, image, source, target := imageStallFixture(t, "image_stop_no_stall")
	h.SetNetworks(imageEpochNetworks{})
	if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: source.ID, State: store.ImageStatePresent, SizeBytes: 42}); err != nil {
		t.Fatal(err)
	}
	sending := make(chan struct{}, 2)
	var stopCalled atomic.Int32
	for _, node := range []*store.Node{source, target} {
		s := newSession(h, nil, nil)
		s.NodeUUID = node.UUID
		s.sendFn = func(_ string, id uint64, value any) error {
			req := value.(rpcRequest)
			switch req.Method {
			case proto.RPCImageSyncListen:
				body, _ := json.Marshal(rpcResponse{Result: json.RawMessage(`{"endpoints":["192.0.2.2:12001"],"fingerprint":"fixture-fingerprint"}`)})
				s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
			case proto.RPCImageSyncSend:
				sending <- struct{}{}
			case proto.RPCImageSyncStop:
				stopCalled.Add(1)
				// Never answer: an uncancelled 10s cleanup RPC would stall StopSessions.
			}
			return nil
		}
		h.sessions[node.UUID] = s
	}
	row, err := h.SyncImageFrom(context.Background(), image.ID, target.UUID, source.UUID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-sending:
	case <-time.After(2 * time.Second):
		t.Fatal("direct image copy did not start sending")
	}
	start := time.Now()
	h.StopSessions()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("StopSessions took %s with unresponsive RPCImageSyncStop, want < 2s", took)
	}
	if got := stopCalled.Load(); got != 0 {
		t.Fatalf("StopSessions sent %d RPCImageSyncStop call(s) on cancelled copy, want 0", got)
	}
	after, err := h.store.ImageNode(image.ID, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != store.ImageStateSyncing || after.TransferID != row.TransferID {
		t.Fatalf("row after StopSessions = (%q, %q), want (%q, %q)", after.State, after.TransferID, store.ImageStateSyncing, row.TransferID)
	}
}

func TestCoordinateModelCopyCancelSkipsHangingStopRPC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sending := make(chan struct{})
	var stopCalled atomic.Int32
	call := func(callCtx context.Context, _ string, method string, _ any, _ bool) (json.RawMessage, error) {
		switch method {
		case proto.RPCModelSyncListen:
			return mustJSON(t, proto.ModelSyncListenResult{
				Endpoints: []string{"10.0.0.2:39123"}, Fingerprint: strings.Repeat("a", 64), TransferID: "transfer-cancel",
			}), nil
		case proto.RPCModelSyncSend:
			close(sending)
			<-callCtx.Done()
			return nil, callCtx.Err()
		case proto.RPCModelSyncStop:
			stopCalled.Add(1)
			<-callCtx.Done()
			return nil, callCtx.Err()
		default:
			return nil, errors.New("unexpected method: " + method)
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := coordinateModelCopy(ctx, proto.ModelSyncCopyRequest{
			TransferID: "transfer-cancel", Key: "7-9", SourceNodeUUID: "source", SourcePath: "src",
			TargetNodeUUID: "target", TargetPath: "dst",
		}, strings.Repeat("c", 64), call)
		done <- err
	}()
	select {
	case <-sending:
	case <-time.After(2 * time.Second):
		t.Fatal("model copy did not enter send")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("coordinateModelCopy err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinateModelCopy stalled after context cancel")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("coordinateModelCopy took %s after cancel, want < 2s", took)
	}
	if got := stopCalled.Load(); got != 0 {
		t.Fatalf("cancelled model copy sent %d RPCModelSyncStop call(s), want 0", got)
	}
}

func TestStopSessionsInterruptsInFlightModelSyncStopRPC(t *testing.T) {
	h, _, _, target := imageStallFixture(t, "model_inflight_stop_cancel")
	stopEntered := make(chan struct{})
	s := newSession(h, nil, nil)
	s.NodeUUID = target.UUID
	s.sendFn = func(_ string, _ uint64, value any) error {
		if req, ok := value.(rpcRequest); ok && req.Method == proto.RPCModelSyncStop {
			close(stopEntered)
		}
		return nil // Never answer so only StopSessions' epoch cancels the call.
	}
	h.sessions[target.UUID] = s
	h.StartSessions()

	done := make(chan error, 1)
	go func() {
		_, err := h.callNodeForModelSync(context.Background(), target.UUID, proto.RPCModelSyncStop, proto.ModelSyncStopParams{TransferID: "t1", Key: "k1"}, false)
		done <- err
	}()
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("RPCModelSyncStop was not sent")
	}
	start := time.Now()
	h.StopSessions()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("in-flight RPCModelSyncStop succeeded after StopSessions")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight RPCModelSyncStop did not unblock on StopSessions")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("StopSessions took %s to interrupt in-flight stop RPC, want < 2s", took)
	}
}

func TestAgentRelayCloseInterruptsMidHandshakeConnection(t *testing.T) {
	relay := NewAgentRelay(nil, nil, func() (uint64, bool) { return 0, false })
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		relay.ServeWS(w, r, r.RemoteAddr)
	}))
	defer srv.Close()

	// Connect over WebSocket and stay silent so ServeWS blocks in AcceptStream/relayLine
	// before registering the connection in relay.conns.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?lane=ctrl"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeWS was not reached")
	}
	// Give ServeWS a brief moment to enter yamux.Server / AcceptStream.
	time.Sleep(30 * time.Millisecond)

	closed := make(chan struct{})
	start := time.Now()
	go func() {
		relay.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("AgentRelay.Close stalled on a silent mid-handshake connection")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("AgentRelay.Close took %s, want < 2s", took)
	}
}

func TestRelaySpliceCancelsStreamOpenWhenGoneCloses(t *testing.T) {
	gone := make(chan struct{})
	openStarted := make(chan struct{})
	openCanceled := make(chan struct{})

	c1, c2 := netPipeYamux(t)
	s1, err := c1.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s2, err := c2.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()

	spliceDone := make(chan struct{})
	go func() {
		defer close(spliceDone)
		relaySplice(s2, func(ctx context.Context) (*yamux.Stream, error) {
			close(openStarted)
			<-ctx.Done()
			close(openCanceled)
			return nil, ctx.Err()
		}, gone)
	}()
	select {
	case <-openStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("relaySplice did not call open")
	}
	start := time.Now()
	close(gone)
	select {
	case <-openCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("closing gone did not cancel open(ctx)")
	}
	select {
	case <-spliceDone:
	case <-time.After(2 * time.Second):
		t.Fatal("relaySplice did not return after gone closed")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("relaySplice took %s after gone closed, want < 2s", took)
	}
}

func netPipeYamux(t *testing.T) (*yamux.Session, *yamux.Session) {
	t.Helper()
	a, b := net.Pipe()
	client, err := yamux.Client(a, laneYamuxConfig(proto.LaneCtrl, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(b, laneYamuxConfig(proto.LaneCtrl, nil), nil)
	if err != nil {
		_ = client.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}
