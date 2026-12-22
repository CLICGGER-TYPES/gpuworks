package deployment

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GPUSelection reports configured cards, never the allocation of a running
// instance. Single-node placement is stored as a node requirement.
func GPUSelection(dep *store.Deployment, reqs map[string][]string) *dto.GPUSelection {
	doc, err := planning.ParsePlacement(dep.Placement)
	if err != nil || doc.PD != nil {
		return nil
	}
	manual := !dep.UnitsAuto
	if dep.NNodes <= 1 {
		_, manual = planning.PinnedNode(reqs)
	}
	if !manual {
		return &dto.GPUSelection{}
	}
	return &dto.GPUSelection{Indexes: doc.GPUIndexes, Editable: dep.State != store.DeployDeleting, Cloneable: doc.OperatorPinned()}
}

// SelectedRankGPUs excludes the platform's current assignment from the
// configured cards displayed for an automatically placed PD unit.
func SelectedRankGPUs(dep *store.Deployment, cards []int) []int {
	if dep.UnitsAuto {
		return nil
	}
	return cards
}

// PreservePlanPin applies ADR 0068 to both evaluation and PUT. Echoing
// the same plan on the same node does not grant new sharing consent.
// The nodes of a multi-node deployment are locked during an edit.
func PreservePlanPin(dep *store.Deployment, reqs map[string][]string, req *dto.DeployRequest) {
	if req.Placement == nil || len(req.Placement.GPUs) == 0 || req.Placement.GPUIndexes != nil || req.Placement.PD != nil || IsAutomaticPlacement(req) {
		return
	}
	if dep.NNodes <= 1 {
		node, ok := planning.PinnedNode(reqs)
		if !ok || node != strings.TrimSpace(req.NodeUUID) {
			return
		}
	} else if dep.UnitsAuto {
		return
	}
	stored, err := planning.ParsePlacement(dep.Placement)
	if err != nil || stored.PD != nil || stored.OperatorPinned() || !slices.Equal(stored.GPUIndexes, req.Placement.GPUs) {
		return
	}
	edited := req.Placement.Clone()
	edited.GPUs, edited.GPUIndexes = nil, stored.GPUIndexes
	req.Placement = edited
}
