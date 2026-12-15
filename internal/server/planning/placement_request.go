package planning

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// placementFromRequest reads a request's typed placement document. Every
// number it states is checked first (RequestPlacementNumbers): a degree of 0
// or below, or a negative card index, is refused with its path rather than
// read as unset the way a stored hint is.
func placementFromRequest(doc *placement.Document) (Placement, error) {
	if doc == nil {
		return Placement{}, nil
	}
	if err := RequestPlacementNumbers(doc); err != nil {
		return Placement{}, err
	}
	out := Placement{
		TP:         placement.Degree(doc.TP),
		PP:         placement.Degree(doc.PP),
		GPUIndexes: append([]int(nil), doc.Pinned()...),
		// The deploy form's "gpus" are the operator's choice; the echoed
		// plan's "gpu_indexes" are not (OperatorPinned).
		operatorChose: doc.GPUs != nil,
		Units:         doc.Clone().Units,
	}
	if doc.PD != nil {
		pd := PDPlacement(*doc.PD.Clone())
		pd.Mode = pdmode.CanonicalName(strings.TrimSpace(pd.Mode))
		for role, shape := range pd.Roles {
			for i := range shape.Units {
				shape.Units[i].NodeUUID = strings.TrimSpace(shape.Units[i].NodeUUID)
				for j := range shape.Units[i].Followers {
					shape.Units[i].Followers[j].NodeUUID = strings.TrimSpace(shape.Units[i].Followers[j].NodeUUID)
				}
			}
			pd.Roles[role] = shape
		}
		out.PD = &pd
	}
	return out, nil
}

// RequestPlacementNumbers refuses a number a request's placement states
// below its minimum (PLACEMENT_NUMBER_INVALID, params.field the path): a
// tensor or pipeline parallel degree is at least one, a card index at least
// zero. A card one rank's list pins twice is PLACEMENT_GPU_DUPLICATE on the
// second statement, in the placement's own cards and in every multi-node and
// PD unit's. A degree the request leaves out is nil, so a zero is always one the
// request wrote. The shape itself - unknown keys, a fraction or text where a
// number goes - was refused when the body was decoded.
func RequestPlacementNumbers(doc *placement.Document) error {
	if doc == nil {
		return nil
	}
	for _, degree := range []struct {
		field string
		value *int
	}{{"placement.tp", doc.TP}, {"placement.pp", doc.PP}} {
		if degree.value != nil && *degree.value < placement.MinDegree {
			return placementNumberInvalid(degree.field, *degree.value, placement.MinDegree)
		}
	}
	lists := []struct {
		field  string
		values []int
	}{{"placement.gpus", doc.GPUs}, {"placement.gpu_indexes", doc.GPUIndexes}}
	for u, unit := range doc.Units {
		lists = append(lists, struct {
			field  string
			values []int
		}{fmt.Sprintf("placement.units[%d].gpus", u), unit.GPUIndexes})
		for f, rank := range unit.Followers {
			lists = append(lists, struct {
				field  string
				values []int
			}{fmt.Sprintf("placement.units[%d].followers[%d].gpus", u, f), rank.GPUIndexes})
		}
	}
	if doc.PD != nil {
		for _, role := range slices.Sorted(maps.Keys(doc.PD.Roles)) {
			for u, unit := range doc.PD.Roles[role].Units {
				prefix := fmt.Sprintf("placement.pd.roles.%s.units[%d]", role, u)
				lists = append(lists, struct {
					field  string
					values []int
				}{prefix + ".gpus", unit.GPUIndexes})
				for f, rank := range unit.Followers {
					lists = append(lists, struct {
						field  string
						values []int
					}{fmt.Sprintf("%s.followers[%d].gpus", prefix, f), rank.GPUIndexes})
				}
			}
		}
	}
	// Each list is the cards of one rank's node: a card is pinned once in
	// it, and the same index on two ranks is two cards.
	for _, list := range lists {
		seen := map[int]bool{}
		for i, index := range list.values {
			field := list.field + "[" + strconv.Itoa(i) + "]"
			if index < 0 {
				return placementNumberInvalid(field, index, 0)
			}
			if seen[index] {
				return messages.NewProductError(messages.ErrorPlacementGPUDuplicate,
					fmt.Sprintf("%s pins card %d a second time", field, index),
					map[string]any{"field": field, "gpu": index})
			}
			seen[index] = true
		}
	}
	return nil
}

func placementNumberInvalid(field string, value, minimum int) error {
	return messages.NewProductError(messages.ErrorPlacementNumberInvalid,
		fmt.Sprintf("%s must be at least %d, not %d", field, minimum, value),
		map[string]any{"field": field, "value": value, "minimum": minimum})
}

// StoredPlacementDocument is a stored placement read back as the document a
// request states (the edit draft): what the deployment's placement means,
// leniently read as every reader of the column does (ParsePlacement), so
// keys and values no reader uses are left out rather than echoed. The card
// list keeps its spelling, since only "gpus" is the operator's choice. A
// card a stored rank pins twice is read once, in every multi-node and PD
// unit as in the placement's own cards (placementIndexes), so an edit of
// another field is not refused for it; a request stating it twice still is
// (RequestPlacementNumbers). A row that places nothing is nil.
func StoredPlacementDocument(stored string) (*placement.Document, error) {
	p, err := ParsePlacement(stored)
	if err != nil {
		return nil, err
	}
	doc := &placement.Document{Units: storedUnits(p.Units)}
	if p.TP > 0 {
		doc.TP = &p.TP
	}
	if p.PP > 0 {
		doc.PP = &p.PP
	}
	if len(p.GPUIndexes) > 0 {
		if p.operatorChose {
			doc.GPUs = p.GPUIndexes
		} else {
			doc.GPUIndexes = p.GPUIndexes
		}
	}
	if p.PD != nil {
		pd := placement.PD(*p.PD)
		pd.Roles = make(map[string]placement.Role, len(p.PD.Roles))
		for name, role := range p.PD.Roles {
			role.Units = storedUnits(role.Units)
			pd.Roles[name] = role
		}
		doc.PD = &pd
	}
	if doc.TP == nil && doc.PP == nil && doc.GPUs == nil && doc.GPUIndexes == nil && doc.PD == nil && len(doc.Units) == 0 {
		return nil, nil
	}
	return doc, nil
}

// storedUnits copies stored units with each rank's cards read once.
func storedUnits(units []placement.Unit) []placement.Unit {
	if units == nil {
		return nil
	}
	out := make([]placement.Unit, len(units))
	for u, unit := range units {
		out[u] = placement.Unit{NodeUUID: unit.NodeUUID, GPUIndexes: storedCards(unit.GPUIndexes)}
		if unit.Followers != nil {
			out[u].Followers = make([]placement.Rank, len(unit.Followers))
			for f, rank := range unit.Followers {
				out[u].Followers[f] = placement.Rank{NodeUUID: rank.NodeUUID, GPUIndexes: storedCards(rank.GPUIndexes)}
			}
		}
	}
	return out
}

// storedCards is one rank's cards, each once, in the order first stated.
func storedCards(cards []int) []int {
	if cards == nil {
		return nil
	}
	return placementIndexes(cards)
}
