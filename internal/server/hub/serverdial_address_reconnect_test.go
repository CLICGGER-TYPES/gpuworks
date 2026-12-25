package hub

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// Accept the TCP connection but never send a challenge. Only cancellation
// can close this handshake before the 15 second authentication deadline.
func acceptStalledDial(t *testing.T, ln net.Listener) net.Conn {
	t.Helper()
	if err := ln.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	raw, err := ln.Accept()
	if err != nil {
		t.Fatalf("did not dial %s: %v", ln.Addr(), err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return raw
}

func assertStalledDialClosed(t *testing.T, raw net.Conn) {
	t.Helper()
	if err := raw.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("stale handshake was not closed: %v", err)
	}
}

func TestServerDialAddressChangeCancelsOldReconnectAndDialsNewAddress(t *testing.T) {
	h, node, token := newServerDialReconnectNode(t)
	old := listenForReconnect(t, h, node)
	ctx, cancel := context.WithCancel(t.Context())
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		h.RunServerDialReconnect(ctx, time.Hour, h.store.ServerDialNodesContext)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-workerDone:
		case <-time.After(3 * time.Second):
			t.Fatal("reconnect worker did not stop after cancellation")
		}
	})
	raw := acceptStalledDial(t, old)
	current := listenForReconnect(t, h, node)
	count := serveReconnectAgent(t, current, node, token, nil, nil)
	h.ResetServerDialBackoff(node.UUID)
	assertStalledDialClosed(t, raw)

	// Accept precedes authentication and registration. Wait for the worker
	// to finish the successful attempt before checking its backoff state.
	waitFor(t, 3*time.Second, func() bool {
		h.reconnectMu.Lock()
		defer h.reconnectMu.Unlock()
		return h.reconnectAttempts[node.UUID] == nil && h.Online(node.UUID)
	}, "new ctrl session")
	h.reconnectMu.Lock()
	state, waiting := h.reconnect[node.UUID]
	h.reconnectMu.Unlock()
	if waiting || count.Load() != 1 {
		t.Fatalf("new ctrl accepts=%d, old backoff=%v (%+v)", count.Load(), waiting, state)
	}
}

// The worker may already have listed this node when an operator moves it.
func TestServerDialReconnectIgnoresStaleDiscoveryAddress(t *testing.T) {
	h, node, token := newServerDialReconnectNode(t)
	old := listenForReconnect(t, h, node)
	stale := *node
	oldCount := serveReconnectAgent(t, old, node, token, nil, nil)
	current := listenForReconnect(t, h, node)
	newCount := serveReconnectAgent(t, current, node, token, nil, nil)
	h.ResetServerDialBackoff(node.UUID)
	if err := h.reconnectServerDialNode(t.Context(), &stale, false, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if oldCount.Load() != 0 || newCount.Load() != 1 || !h.Online(node.UUID) {
		t.Fatalf("ctrl accepts: old=%d new=%d online=%v", oldCount.Load(), newCount.Load(), h.Online(node.UUID))
	}
}
