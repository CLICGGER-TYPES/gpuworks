package hub

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// A node RPC that may change something is marked on the request's write
// ledger before it is sent, so a refusal after it is "the outcome is
// unknown", not "nothing ran"; a read-only one is not marked (ADR 0147
// decision 3 B).
func TestAChangingRPCIsMarkedBeforeItIsSent(t *testing.T) {
	var marksAtSend []int64
	var ledger *rpccontext.Ledger
	var sent []string
	stop := rpccontext.ObserveLedgers(rpccontext.LedgerObserver{Sent: func(_ context.Context, s rpccontext.Send) {
		if s == rpccontext.RPCSend {
			sent = append(sent, "rpc")
		}
	}})
	defer stop()
	s := newSession(nil, nil, nil)
	s.NodeUUID = "node-1"
	s.sendFn = func(_ string, id uint64, value any) error {
		marksAtSend = append(marksAtSend, ledger.Marks(rpccontext.RPCSend))
		body, _ := json.Marshal(rpcResponse{Result: json.RawMessage(`{}`)})
		s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
		return nil
	}
	ctx, l, end := rpccontext.OpenLedger(context.Background())
	defer end()
	ledger = l
	if _, err := s.Call(ctx, proto.RPCFSList, nil); err != nil {
		t.Fatal(err)
	}
	if !l.Empty() || len(sent) != 0 {
		t.Fatal("a read-only RPC was marked")
	}
	if _, err := s.Call(ctx, proto.RPCRuntimeRestart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CallLong(ctx, "a.method.not.registered", nil); err != nil {
		t.Fatal(err)
	}
	if want := []int64{0, 1, 2}; len(marksAtSend) != 3 || marksAtSend[0] != want[0] || marksAtSend[1] != want[1] || marksAtSend[2] != want[2] {
		t.Fatalf("marks at each send = %v, want %v: a changing RPC is marked before it is sent", marksAtSend, want)
	}
	if len(sent) != 2 {
		t.Fatalf("observed changing RPCs = %d, want 2", len(sent))
	}
}

// A send that fails is still marked: the mark is made before the send and
// the send may have reached the agent.
func TestAChangingRPCWhoseSendFailsStaysMarked(t *testing.T) {
	s := newSession(nil, nil, nil)
	s.NodeUUID = "node-1"
	s.sendFn = func(string, uint64, any) error { return errors.New("ctrl write failed") }
	ctx, l, end := rpccontext.OpenLedger(context.Background())
	defer end()
	if _, err := s.Call(ctx, proto.RPCImagePull, nil); err == nil {
		t.Fatal("no error")
	}
	if l.Marks(rpccontext.RPCSend) != 1 {
		t.Fatal("a changing RPC whose send failed was not marked")
	}
}

// A request's full replay and its managed-directory release change what a
// node runs or keeps: each is marked on the request's write ledger before it
// reaches the session, and counted with the request's context; a node
// without a session is sent nothing and nothing is marked (ADR 0147
// decision 3 B).
func TestARequestsDesiredStatePushesAreMarkedBeforeTheyAreSent(t *testing.T) {
	h := newTestHub(t)
	uuid, _ := newTestNode(t, h.store)
	ctx, l, end := rpccontext.OpenLedger(context.Background())
	defer end()
	var carried []bool
	stop := rpccontext.ObserveLedgers(rpccontext.LedgerObserver{Sent: func(sendCtx context.Context, s rpccontext.Send) {
		if s == rpccontext.RPCSend {
			carried = append(carried, rpccontext.LedgerFrom(sendCtx) == l)
		}
	}})
	defer stop()
	var marksAtSend []int64
	s, _ := recordingSession(h, uuid, []string{proto.CapManagedDirs}, nil)
	s.sendFn = func(string, uint64, any) error {
		marksAtSend = append(marksAtSend, l.Marks(rpccontext.RPCSend))
		return nil
	}
	h.sessions[uuid] = s

	if err := h.SyncNodeContext(ctx, "no-such-node"); err == nil {
		t.Fatal("a node without a session was synced")
	}
	if !l.Empty() || len(carried) != 0 {
		t.Fatal("a sync that sent nothing was marked or counted")
	}
	if err := h.SyncNodeContext(ctx, uuid); err != nil {
		t.Fatal(err)
	}
	if sent := h.ReleaseDeploymentDirsContext(ctx, 7); sent != 1 {
		t.Fatalf("released to %d sessions, want 1", sent)
	}
	// The replay sends its state; the release sends one update.
	if len(marksAtSend) < 2 || marksAtSend[0] != 1 || marksAtSend[len(marksAtSend)-1] != 2 {
		t.Fatalf("marks at each send = %v: each push is marked before it is sent", marksAtSend)
	}
	if len(carried) != 2 || !carried[0] || !carried[1] {
		t.Fatalf("counted pushes carrying the request's ledger = %v, want [true true]", carried)
	}
}
