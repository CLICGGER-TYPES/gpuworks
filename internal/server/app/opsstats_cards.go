package app

import (
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// heldCards is one reading of the card-time snapshot, the one place the
// measure of a held card is computed (ADR 0103 decision 1): which card of an
// online node each awake instance holds and its share of it. The card time
// of stats.db and the metered card time are both counted from it, so the
// two never measure a card differently.
type heldCards struct {
	// models names each card's model, for the GPU rows.
	models map[rollup.GPUKey]string
	// cards are the cards the cluster has for scheduling: a card owned
	// elsewhere is never the platform's to schedule and is left out.
	cards []rollup.Card
	// instances are the awake instances, each with the cards it holds on
	// an online node and its deployment's owner.
	instances []rollup.CardHolding
}

// readHeldCards reads snap. A card counts as capacity, and as schedulable
// once an operator enables scheduling on a held one (Node.CardTakesWork); one
// a deployment was pinned to by hand does not, since the scheduler never uses
// it on its own (ADR 0068). A card the node's runtime does not carry is not
// capacity either: nothing can be placed on it. An instance's card on a node
// that is offline, or that is gone, is not held. A dGPU slice holds its
// deployment's memory limit's share of the card, at most the whole card.
func readHeldCards(snap store.GPUTimeSnapshot) heldCards {
	out := heldCards{models: make(map[rollup.GPUKey]string, len(snap.Cards)), cards: make([]rollup.Card, 0, len(snap.Cards))}
	type cardKey struct {
		node  uint
		ident string
	}
	byIdent := make(map[cardKey]store.GPU, len(snap.Cards))
	for _, c := range snap.Cards {
		if node, ok := snap.NodeUUIDs[c.NodeID]; ok {
			out.models[rollup.GPUKey{NodeUUID: node, GPUIndex: c.Index, GPUUUID: c.UUID}] = c.Name
		}
		byIdent[cardKey{c.NodeID, c.Ident}] = c
		if c.Ownership != "" {
			continue
		}
		host := snap.NodeHosts[c.NodeID]
		out.cards = append(out.cards, rollup.Card{Model: c.Name, Schedulable: host.CardTakesWork(c)})
	}
	out.instances = make([]rollup.CardHolding, 0, len(snap.Holdings))
	for _, h := range snap.Holdings {
		held := rollup.CardHolding{TenantID: uint(h.TenantID), OwnerAccountID: h.OwnerAccountID, DeploymentID: h.DeploymentID}
		for _, ident := range h.Idents {
			card, ok := byIdent[cardKey{h.NodeID, ident}]
			if !ok {
				continue
			}
			share := 1.0
			if h.VRAMLimitBytes > 0 && card.MemoryTotal > 0 {
				share = min(1, float64(h.VRAMLimitBytes)/float64(card.MemoryTotal))
			}
			held.Cards = append(held.Cards, rollup.HeldCard{Model: card.Name, Share: share})
		}
		out.instances = append(out.instances, held)
	}
	return out
}
