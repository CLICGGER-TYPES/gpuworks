package hub

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agentconf"
)

// Both addresses reach the same agent, so the new data connection must
// authenticate against the original ctrl session. Keep the old address live
// and count every connection to it, including any stray reconnects.
type serverDialAddresses struct {
	net.Listener
	incoming chan net.Conn
	ctx      context.Context
}

func (l *serverDialAddresses) Accept() (net.Conn, error) {
	select {
	case c := <-l.incoming:
		return c, nil
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}

func TestServerDialAddressChangeRestartsDataLaneAtNewAddress(t *testing.T) {
	h, node, token := newServerDialReconnectNode(t)
	old := listenForReconnect(t, h, node)
	ctx, cancel := context.WithCancel(t.Context())
	ln := &serverDialAddresses{Listener: old, incoming: make(chan net.Conn), ctx: ctx}
	var workers sync.WaitGroup
	serve := func(front net.Listener) *atomic.Int32 {
		var count atomic.Int32
		workers.Go(func() {
			for {
				c, err := front.Accept()
				if err != nil {
					return
				}
				count.Add(1)
				select {
				case ln.incoming <- c:
				case <-ctx.Done():
					_ = c.Close()
					return
				}
			}
		})
		return &count
	}
	oldCount := serve(old)
	creds := agentconn.Credentials{NodeUUID: node.UUID, NodeToken: token, ConnectMode: agentconf.ServerDial, DataLane: true}
	workers.Go(func() {
		err := agentconn.ServeServerDial(ctx, ln, func() *agentconn.Conn {
			return agentconn.New(creds, nil, reverseDataHandlers{}, emptyProber{}, h.log)
		}, nil)
		if err != nil {
			t.Errorf("serve server_dial: %v", err)
		}
	})
	t.Cleanup(func() {
		cancel()
		_ = old.Close()
		workers.Wait()
	})
	if err := h.ReconnectServerDial(ctx, node.UUID); err != nil {
		t.Fatal(err)
	}
	s := h.session(node.UUID)
	if s == nil {
		t.Fatal("control session missing")
	}
	waitFor(t, 3*time.Second, func() bool { return s.DataLaneState() == "attached" }, "initial data lane")
	s.dataMu.Lock()
	first := s.data
	s.dataMu.Unlock()

	// The intermediate endpoint accepts TCP but never sends a challenge.
	// The next update must interrupt authentication, not wait for its 15s deadline.
	stalled := listenForReconnect(t, h, node)
	h.ResetServerDialBackoff(node.UUID)
	raw := acceptStalledDial(t, stalled)
	if !first.IsClosed() {
		t.Fatal("original data lane still open")
	}
	current := listenForReconnect(t, h, node)
	count := serve(current)
	h.ResetServerDialBackoff(node.UUID)
	assertStalledDialClosed(t, raw)
	waitFor(t, 3*time.Second, func() bool {
		return count.Load() == 1 && s.DataLaneState() == "attached"
	}, "data lane at the new address")
	assertReverseModelData(t, s)

	// Lose the replacement once more to exercise the normal retry path.
	s.dataMu.Lock()
	replacement := s.data
	s.dataMu.Unlock()
	_ = replacement.Close()
	waitFor(t, 3*time.Second, func() bool {
		return count.Load() == 2 && s.DataLaneState() == "attached"
	}, "retry at the new address")
	assertReverseModelData(t, s)
	if h.session(node.UUID) != s || oldCount.Load() != 2 {
		t.Fatalf("ctrl replaced or old endpoint redialed: original ctrl=%v old accepts=%d", h.session(node.UUID) == s, oldCount.Load())
	}
}
