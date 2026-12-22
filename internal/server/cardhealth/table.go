package cardhealth

import (
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Table is a node's checks as a person is shown them, with what they can do
// about them.
type Table struct {
	View
	NodeUUID string
	// CanRecheck says the runtime check can be run on the cards now.
	CanRecheck bool
	// Notice is why the table is empty or stale, nil when it is neither.
	Notice *Notice
}

// Notice explains why current checks are unavailable.
type Notice struct {
	// Code is one of messages.CardChecks* or ErrorCardChecksUnsupported.
	Code string
	// Warning says somebody should look into it.
	Warning bool
}

// NodeTable lays out the checks of the node uuid, or of its one card named by
// card (accelerator.CardIdent) unless that is empty. last is the node's last
// snapshot (Tracker.Node); a node that has not reported yet has an empty
// table. It is KindNotFound when the node cannot be read.
func NodeTable(st CardStore, last func(nodeUUID string) (NodeSnapshot, bool), sessions Sessions, uuid, card string, now func() time.Time) (Table, error) {
	node, err := FindNode(st, uuid)
	if err != nil {
		return Table{}, err
	}
	snap, ok := last(node.UUID)
	if !ok {
		snap = NodeSnapshot{NodeID: node.ID}
	}
	if sessions.Online != nil {
		// The session says whether the node is there; the snapshot only
		// whether it has reported since.
		snap.Online = sessions.Online(node.UUID)
	}
	if card != "" {
		snap.Cards = slices.DeleteFunc(snap.Cards, func(c CardSnapshot) bool { return c.Ident != card })
	}
	view := BuildView(snap, now().UTC())
	supported := sessions.supportsChecks(node.UUID)
	return Table{
		View: view, NodeUUID: node.UUID,
		CanRecheck: snap.Online && supported && slices.Contains(view.Checks, accelerator.CheckRuntime),
		Notice:     noticeFor(node.Cards, card, snap, view, supported),
	}, nil
}

// noticeFor is why the view of the selected card, or of every card, has no
// current checks to show; nil when it has. Whose the cards are is told before
// what the agent supports: an upgrade does not help a card the host cannot
// use.
func noticeFor(cards []NodeCard, selected string, snap NodeSnapshot, view View, supported bool) *Notice {
	if !snap.Online {
		return &Notice{Code: messages.CardChecksOffline, Warning: true}
	}
	if snap.ReceivedAt.IsZero() || view.Stale {
		if !supported {
			return &Notice{Code: messages.ErrorCardChecksUnsupported}
		}
		if !snap.ReceivedAt.IsZero() && view.Stale {
			return &Notice{Code: messages.CardChecksStale, Warning: true}
		}
		return &Notice{Code: messages.CardChecksWaiting}
	}

	count, usable := 0, 0
	ownership := ""
	for _, card := range cards {
		if selected != "" && accelerator.CardIdent(card.UUID, card.PCIeBDF) != selected {
			continue
		}
		count++
		if accelerator.CardUsable(card.Ownership) {
			usable++
		}
		if count == 1 {
			ownership = card.Ownership
		} else if ownership != card.Ownership {
			ownership = "mixed"
		}
	}
	if count == 0 {
		return &Notice{Code: messages.CardChecksNoCards}
	}
	if usable == 0 {
		switch ownership {
		case accelerator.CardPassedThrough:
			return &Notice{Code: messages.CardChecksPassthrough}
		case accelerator.CardWithoutDriver:
			return &Notice{Code: messages.CardChecksNoDriver}
		case accelerator.CardHeldElsewhere:
			return &Notice{Code: messages.CardChecksHeldElsewhere}
		default:
			return &Notice{Code: messages.CardChecksNoUsableCards}
		}
	}
	if !supported {
		return &Notice{Code: messages.ErrorCardChecksUnsupported}
	}
	for _, card := range snap.Cards {
		if len(card.Checks) > 0 {
			return nil
		}
	}
	return &Notice{Code: messages.CardChecksWaiting}
}
