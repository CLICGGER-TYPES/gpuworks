package cardhealth

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Node is a stored node as the card checks read it.
type Node struct {
	ID   uint
	UUID string
	// Cards are its cards, nil when they were not read.
	Cards []NodeCard
}

// NodeCard is one stored card of a node.
type NodeCard struct {
	// Ident is the key the card is stored under and its records name it by:
	// its hardware identity, or its index when the card has none.
	Ident               string
	UUID, PCIeBDF, Name string
	Index               int
	// Ownership is empty for a card this node may use, otherwise why not
	// (accelerator.Card*).
	Ownership string
}

// NodeStore reads a node by its UUID, without its cards.
type NodeStore interface {
	Node(uuid string) (Node, error)
}

// CardStore reads a node by its UUID, with its cards.
type CardStore interface {
	NodeWithCards(uuid string) (Node, error)
}

// FindNode reads the node uuid with its cards. Any failure is KindNotFound.
func FindNode(st CardStore, uuid string) (Node, error) {
	node, err := st.NodeWithCards(uuid)
	if err != nil {
		return Node{}, refused(KindNotFound, err)
	}
	return node, nil
}

// Sessions is what the server knows of its nodes' agent sessions.
type Sessions struct {
	// Online reports a node connected. Without it a request is sent to any
	// node, and a table takes the word of the node's last report.
	Online func(nodeUUID string) bool
	// Reconnecting reports a node that is not online because its session is
	// moving here (nil: none is). Only requests to an agent ask it.
	Reconnecting func(nodeUUID string) bool
	// Caps are the capabilities a node's agent announced (nil: none).
	Caps func(nodeUUID string) []string
}

func (s Sessions) supportsChecks(nodeUUID string) bool {
	return s.Caps != nil && slices.Contains(s.Caps(nodeUUID), proto.CapCardChecks)
}

// reachable refuses, with the reason, a node whose agent cannot be asked
// about its checks: offline, or too old to have them. A session that is
// moving here is a *messages.Refusal.
func (s Sessions) reachable(nodeUUID string) error {
	if s.Online != nil && !s.Online(nodeUUID) {
		if s.Reconnecting != nil && s.Reconnecting(nodeUUID) {
			return messages.NodeSessionReconnectingRefusal(nodeUUID)
		}
		return refused(KindConflict, messages.NewProductError(messages.ErrorNodeOffline, "the node is offline", nil))
	}
	if !s.supportsChecks(nodeUUID) {
		return refused(KindConflict, messages.NewProductError(messages.ErrorCardChecksUnsupported, "the node's agent predates card checks; upgrade it", nil))
	}
	return nil
}
