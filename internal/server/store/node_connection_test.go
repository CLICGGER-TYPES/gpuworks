package store_test

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A node has joined once the server accepted a session of its agent, which
// wrote its last-seen time and took it out of connecting for good. A node
// registered and given its token but never connected has not, nor has a row
// an older caller registered with a last-seen time and no session.
func TestNodeHasJoinedOnlyAfterAnAcceptedSession(t *testing.T) {
	seen := time.Now()
	for _, tc := range []struct {
		name string
		node *store.Node
		want bool
	}{
		{"nil", nil, false},
		{"pending", &store.Node{State: store.NodeStateConnecting}, false},
		{"registered by an older caller", &store.Node{State: store.NodeStateConnecting, LastSeenAt: &seen}, false},
		{"online", &store.Node{State: store.NodeStateOnline, LastSeenAt: &seen}, true},
		{"offline", &store.Node{State: store.NodeStateOffline, LastSeenAt: &seen}, true},
		{"offline under recovery", &store.Node{State: store.NodeStateOffline, LastSeenAt: &seen, RecoveryPhase: "probing"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.node.HasJoined(); got != tc.want {
				t.Fatalf("HasJoined = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNodeConnectionPresentationSeparatesSessionsFromStoredFacts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		node      *store.Node
		connected bool
		want      string
	}{
		{"nil", nil, false, ""},
		{"old online", &store.Node{State: store.NodeStateOnline}, false, store.NodeStateConnecting},
		{"explicit offline", &store.Node{State: store.NodeStateOffline}, false, store.NodeStateOffline},
		{"pending", &store.Node{State: store.NodeStateConnecting}, false, store.NodeStateConnecting},
		{"authenticated before write", &store.Node{State: store.NodeStateOffline}, true, store.NodeStateOnline},
		{"existing recovery", &store.Node{State: store.NodeStateOffline, RecoveryPhase: "probing"}, false, store.NodeStateConnecting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.node.ConnectionStateForSession(tc.connected); got != tc.want {
				t.Fatalf("connection state=%q want=%q", got, tc.want)
			}
		})
	}
}
