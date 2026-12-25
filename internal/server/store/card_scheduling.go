package store

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// An operator's say over one card, the way NodeScheduling is over a node.
//
// Both enabling and disabling scheduling persist until the operator changes
// their decision. Reports keep health and outside-use facts current without
// revoking that decision. Ownership remains a hard boundary.

// ErrInvalidCardScheduling, ErrCardNotOwned and ErrCardRuntimeRefused are
// the refusals of SetCardScheduling.
var (
	ErrInvalidCardScheduling = errors.New("card scheduling is not one of stopped, schedulable")
	ErrCardNotOwned          = errors.New("the card is not this node's to use")
	// ErrCardRuntimeRefused is wrapped, with a *messages.ProductError naming
	// ACCELERATOR_RUNTIME_UNSUPPORTED or ACCELERATOR_RUNTIME_UNREPORTED, by
	// SetCardScheduling asked to make a card schedulable on a node whose
	// runtime does not carry the card's vendor.
	ErrCardRuntimeRefused = errors.New("the card cannot be scheduled on this node's runtime")
)

// CardScheduling is what an operator sets a card to.
type CardScheduling string

const (
	CardSchedulingStopped     CardScheduling = "stopped"
	CardSchedulingSchedulable CardScheduling = "schedulable"
)

// Valid reports whether s is one of the card scheduling states.
func (s CardScheduling) Valid() bool {
	return s == CardSchedulingStopped || s == CardSchedulingSchedulable
}

// SetCardScheduling records an operator's decision about one card of a node,
// named by its identity (accelerator.CardIdent). Enabling it records explicit
// intent even when it is healthy now, so later reports cannot revoke it.
// A card that is not this node's to use cannot be enabled, nor can one this
// node's runtime does not carry (ErrCardRuntimeRefused, wrapping a
// *messages.ProductError with ACCELERATOR_RUNTIME_UNSUPPORTED or
// ACCELERATOR_RUNTIME_UNREPORTED), nor can one a card holder holds
// (ErrCardHeld, wrapping the hold's product error); a held card may still be
// stopped.
func (s *Store) SetCardScheduling(nodeUUID, ident string, to CardScheduling) (*GPU, error) {
	if !to.Valid() {
		return nil, ErrInvalidCardScheduling
	}
	node, err := s.NodeByUUID(nodeUUID)
	if err != nil {
		return nil, err
	}
	var card GPU
	if err := s.db.Where("node_id = ? AND ident = ?", node.ID, ident).First(&card).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	updates := map[string]any{"scheduling_stopped": to == CardSchedulingStopped, "scheduling_allowed_at": nil}
	if to == CardSchedulingSchedulable {
		if !accelerator.CardUsable(card.Ownership) {
			return nil, ErrCardNotOwned
		}
		if mismatch := node.CardRuntimeRefusal(card); mismatch != nil {
			return nil, fmt.Errorf("%w: %w", ErrCardRuntimeRefused, cardRuntimeRefusalError(mismatch))
		}
		if src, hold := s.admission.cardHoldOf(cardHoldFacts(nodeHoldFacts(node), &card)); src != SchedulingBySelf {
			return nil, fmt.Errorf("%w: %w", ErrCardHeld, hold.ProductError())
		}
		updates["scheduling_allowed_at"] = time.Now().UTC()
	}
	if err := s.db.Model(&GPU{}).Where("id = ?", card.ID).Updates(updates).Error; err != nil {
		return nil, err
	}
	// Placing work reads the cards through the node: every deployment
	// waiting for room is reconciled, as when a node is uncordoned.
	s.publishNode(nodeUUID, NodeChangeScheduling)
	if err := s.db.First(&card, card.ID).Error; err != nil {
		return nil, err
	}
	return &card, nil
}

// SchedulingActions are what an operator may do to the card now: stop it
// (unless they already have), or make it schedulable (when they stopped it,
// or the platform's verdict keeps work off it) unless a card holder holds
// it. The server answers this so a client never works it out (frontend
// makes no business decisions). A reader that holds the node asks
// Node.CardSchedulingActions, which also accounts for the host's runtime.
func (g GPU) SchedulingActions() []string {
	if !accelerator.CardUsable(g.Ownership) {
		return nil
	}
	var actions []string
	if !g.SchedulingStopped {
		actions = append(actions, string(CardSchedulingStopped))
	}
	if !g.HeldByHolder() && (g.SchedulingStopped || !g.CanTakeWork()) {
		actions = append(actions, string(CardSchedulingSchedulable))
	}
	return actions
}

// CardSchedulingActions are SchedulingActions for one card of this node, or
// none when this node's runtime does not carry the card: it cannot take work
// whatever an operator decides, so neither enabling it nor a one-way stop is
// offered (the UI would have no action left to undo a stop).
func (n *Node) CardSchedulingActions(g GPU) []string {
	if n.CardRuntimeRefusal(g) != nil {
		return nil
	}
	return g.SchedulingActions()
}

// cardRuntimeRefusalError turns the host mismatch into the structured refusal
// an operator sees: missing facts are reported as unreported, wrong facts as
// unsupported, with the same code and params a deployment refusal carries.
func cardRuntimeRefusalError(mismatch *accelerator.RuntimeMismatch) *messages.ProductError {
	vendor := accelerator.VendorBrand(mismatch.Vendor)
	if mismatch.MissingFacts {
		return messages.NewProductError(proto.ErrorAcceleratorRuntimeUnreported,
			"the node has not reported all runtime facts required by "+vendor,
			mismatch.Params())
	}
	return messages.NewProductError(proto.ErrorAcceleratorRuntimeUnsupported,
		fmt.Sprintf("%s requires %s; the node reports %s/%s and %s", vendor, mismatch.Requirement(), mismatch.Actual.OS, mismatch.Actual.Arch, mismatch.Actual.Driver),
		mismatch.Params())
}
