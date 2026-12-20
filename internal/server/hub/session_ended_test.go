package hub

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type failingWriteConn struct {
	net.Conn
	err error
}

func (c failingWriteConn) Write([]byte) (int, error)        { return 0, c.err }
func (c failingWriteConn) SetWriteDeadline(time.Time) error { return nil }
func (c failingWriteConn) Close() error                     { return nil }

// CallNode, ProbeModelPath, and ProbeImagePathResult return typed NODE_OFFLINE
// errors naming the node when a node has no session, closes mid-RPC, or resets
// its ctrl stream on write, and retryable NODE_SESSION_RECONNECTING during
// session migration grace (GWKS-916, ADR 0067).
func TestSessionEndedErrorsCarryTypedNodeOfflineAndReconnectingCodes(t *testing.T) {
	h := newTestHub(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	h.SetClusterClock(func() time.Time { return now })

	targetUUID, _ := newTestNode(t, h.store)
	sourceUUID, _ := newTestNode(t, h.store)
	if err := h.store.SetNodeState(targetUUID, store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetNodeState(sourceUUID, store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	img, err := h.store.UpsertImage(&store.Image{ImageRef: "vllm/vllm-openai:v1", Engine: "vllm"})
	if err != nil {
		t.Fatal(err)
	}

	assertNodeOffline := func(t *testing.T, label, wantNode string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: got nil, want NODE_OFFLINE for %s", label, wantNode)
		}
		var product *messages.ProductError
		if !errors.As(err, &product) {
			t.Fatalf("%s: %v does not wrap *messages.ProductError", label, err)
		}
		if product.Code() != messages.ErrorNodeOffline || product.Params()["node"] != wantNode {
			t.Fatalf("%s: code=%q params=%v, want %s node=%s", label, product.Code(), product.Params(), messages.ErrorNodeOffline, wantNode)
		}
	}

	// 1) Offline node: CallNode, ProbeModelPath, ProbeImagePathResult -> NODE_OFFLINE.
	_, err = h.CallNode(context.Background(), targetUUID, proto.RPCFSList, map[string]string{"path": "/"})
	assertNodeOffline(t, "CallNode offline", targetUUID, err)

	err = h.ProbeModelPath(context.Background(), proto.ModelSyncCopyRequest{
		Key: "m1", SourceNodeUUID: sourceUUID, TargetNodeUUID: targetUUID,
	})
	assertNodeOffline(t, "ProbeModelPath target offline", targetUUID, err)

	_, err = h.ProbeImagePathResult(context.Background(), img.ID, targetUUID, sourceUUID)
	assertNodeOffline(t, "ProbeImagePathResult target offline", targetUUID, err)

	// 2) Ctrl write failure (yamux stream reset) ends the session and wraps NODE_OFFLINE.
	resetErr := errors.New("stream reset")
	s := &Session{
		NodeUUID: targetUUID,
		hub:      h,
		ctrl:     failingWriteConn{err: resetErr},
		pending:  map[uint64]chan proto.Envelope{},
		closed:   make(chan struct{}),
	}
	h.mu.Lock()
	h.sessions[targetUUID] = s
	h.mu.Unlock()

	_, err = h.CallNode(context.Background(), targetUUID, proto.RPCFSList, map[string]string{"path": "/"})
	assertNodeOffline(t, "CallNode ctrl stream reset", targetUUID, err)
	if !errors.Is(err, resetErr) {
		t.Fatalf("CallNode ctrl stream reset lost cause %v: %v", resetErr, err)
	}

	// 3) Session closes while RPC is in flight -> typed NODE_OFFLINE.
	started := make(chan struct{})
	inFlight := &Session{
		NodeUUID: targetUUID,
		hub:      h,
		sendFn: func(string, uint64, any) error {
			close(started)
			return nil
		},
		pending: map[uint64]chan proto.Envelope{},
		closed:  make(chan struct{}),
	}
	h.mu.Lock()
	h.sessions[targetUUID] = inFlight
	h.mu.Unlock()

	callErrCh := make(chan error, 1)
	go func() {
		_, callErr := h.CallNode(context.Background(), targetUUID, proto.RPCNodeDoctor, map[string]any{})
		callErrCh <- callErr
	}()
	<-started
	close(inFlight.closed)
	assertNodeOffline(t, "CallNode closed mid-RPC", targetUUID, <-callErrCh)
	h.mu.Lock()
	delete(h.sessions, targetUUID)
	h.mu.Unlock()

	// 4) During session migration grace for a node still marked online -> 503 NODE_SESSION_RECONNECTING.
	if err := h.store.SetNodeState(targetUUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	h.NoteObservationStart()
	for name, probeErr := range map[string]error{
		"ProbeModelPath": h.ProbeModelPath(context.Background(), proto.ModelSyncCopyRequest{
			Key: "m1", SourceNodeUUID: sourceUUID, TargetNodeUUID: targetUUID,
		}),
		"ProbeImagePathResult": func() error {
			_, e := h.ProbeImagePathResult(context.Background(), img.ID, targetUUID, sourceUUID)
			return e
		}(),
	} {
		var refusal *messages.Refusal
		if !errors.As(probeErr, &refusal) || refusal.Code() != messages.ErrorNodeSessionReconnecting || refusal.Params()["node"] != targetUUID {
			t.Fatalf("%s during grace = %v, want %s for %s", name, probeErr, messages.ErrorNodeSessionReconnecting, targetUUID)
		}
	}

	// Zero-value sessionEndedError.Unwrap returns untyped nil (no typed-nil interface).
	if err := (&sessionEndedError{}).Unwrap(); err != nil {
		t.Fatalf("zero sessionEndedError.Unwrap() = %#v, want nil", err)
	}
}
