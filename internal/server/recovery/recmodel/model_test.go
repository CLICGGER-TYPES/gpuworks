package recmodel

import (
	"testing"
	"time"
)

func TestNodeHasJoinedMatchesStoreSemantics(t *testing.T) {
	seen := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		node Node
		want bool
	}{
		{name: "never seen", node: Node{State: "offline"}, want: false},
		{name: "connecting even with last_seen_at", node: Node{State: NodeStateConnecting, LastSeenAt: &seen}, want: false},
		{name: "connecting without last_seen_at", node: Node{State: NodeStateConnecting}, want: false},
		{name: "online with last_seen_at", node: Node{State: NodeStateOnline, LastSeenAt: &seen}, want: true},
		{name: "offline with last_seen_at", node: Node{State: "offline", LastSeenAt: &seen}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.node.HasJoined(); got != tt.want {
				t.Fatalf("Node%+v.HasJoined() = %v, want %v", tt.node, got, tt.want)
			}
		})
	}
}
