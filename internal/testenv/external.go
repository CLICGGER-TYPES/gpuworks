package testenv

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// CreatePendingNode creates credentials for a real external agent. The caller
// is responsible for installing that agent and may then use WaitNodeOnlineUUID.
func (e *Env) CreatePendingNode(t testing.TB, name string) (uuid, token string) {
	t.Helper()
	node, token, err := e.Store().CreateNodePending(name)
	if err != nil {
		t.Fatalf("create pending node %q: %v", name, err)
	}
	return node.UUID, token
}

// holdsSession reports whether this server holds the node's session. A
// graceful server stop leaves the node's row online (ADR 0074, 2026-12-04
// amendment), so after a restart only the session says the node is back.
func (e *Env) holdsSession(uuid string) bool {
	return e.app == nil || e.app.Hub().Online(uuid)
}

// NodeOnlineUUID reports whether the node is online right now. A server_dial
// node can come online without the caller's own dial: the hub redials every
// registered server_dial address on its reconnect interval, and an agent serves
// one server connection at a time.
func (e *Env) NodeOnlineUUID(uuid string) bool {
	nodes, err := e.Store().ListNodes()
	if err != nil {
		return false
	}
	for _, node := range nodes {
		if node.UUID == uuid {
			return node.State == store.NodeStateOnline && e.holdsSession(uuid)
		}
	}
	return false
}

func (e *Env) WaitNodeOnlineUUID(t testing.TB, uuid string) {
	e.WaitNodeStateUUID(t, uuid, store.NodeStateOnline, 3*time.Minute)
}

func (e *Env) WaitNodeStateUUID(t testing.TB, uuid, state string, timeout time.Duration) {
	t.Helper()
	e.Eventually(t, timeout, func() bool {
		nodes, err := e.Store().ListNodes()
		if err != nil {
			return false
		}
		for _, node := range nodes {
			if node.UUID == uuid {
				return node.State == state && (state != store.NodeStateOnline || e.holdsSession(uuid))
			}
		}
		return false
	})
}

// StopAgent stops one in-process agent without waiting for its node to go
// offline, which a node whose connection the server refused never does
// (StopNode would wait on it); StartNode starts it again. It returns once
// the server holds no session for the node.
func (e *Env) StopAgent(t testing.TB, name string) {
	t.Helper()
	e.nodesMu.Lock()
	n := e.nodes[name]
	e.nodesMu.Unlock()
	if n == nil {
		t.Fatalf("unknown test node %q", name)
		return
	}
	if n.cancel != nil {
		n.cancel()
	}
	e.waitFor(t, "no session for "+name, func() (bool, string) {
		return !e.app.Hub().Online(n.UUID), "the server still holds its session"
	})
}
