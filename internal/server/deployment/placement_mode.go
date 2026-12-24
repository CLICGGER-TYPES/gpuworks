package deployment

import (
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Placement modes of a multi-node or PD deployment, as the API states them.
const (
	placementModeAuto   = "auto"   // the platform places its units
	placementModeManual = "manual" // the operator names their nodes
)

// UnitsPlacementMode is the deployment's placement mode as the API states
// it: "auto" or "manual" for a multi-node or PD deployment, "" for a
// single-node one (its draft says, from its node requirements).
func UnitsPlacementMode(dep *store.Deployment) string {
	pd, _ := planning.PDOf(dep.Placement)
	if dep.NNodes <= 1 && pd == nil {
		return ""
	}
	if dep.UnitsAuto {
		return placementModeAuto
	}
	return placementModeManual
}

// SetPlacementMode switches a multi-node or PD deployment between automatic
// placement and the operator's own. Nothing restarts: the units keep their
// nodes, and the mode decides what happens when one next starts. Switching
// to automatic drops the PD units' pinned cards, which the platform then
// picks; a placement changed since it was read is KindConflict and nothing is
// written. It answers the deployment as stored.
func (s *Settings) SetPlacementMode(req dto.PlacementModeRequest) (*store.Deployment, error) {
	if req.Mode != placementModeAuto && req.Mode != placementModeManual {
		return nil, invalid(productError(messages.ErrorFieldInvalid, "mode is auto or manual", map[string]any{"field": "mode"}))
	}
	if UnitsPlacementMode(s.dep) == "" {
		return nil, invalid(productError(messages.ErrorPlacementModeShape, "a single-node deployment states its placement in its node requirements", nil))
	}
	auto := req.Mode == placementModeAuto
	placement := "" // keeps the stored one
	if pd, _ := planning.PDOf(s.dep.Placement); pd != nil && auto {
		encoded, err := planning.WithPD(s.dep.Placement, withoutPinnedGPUs(pd))
		if err != nil {
			return nil, internal(err)
		}
		placement = encoded
	}
	if err := s.c.store.SetDeploymentUnitsAuto(s.dep.ID, auto, s.dep.Placement, placement); err != nil {
		if errors.Is(err, store.ErrStateChanged) {
			return nil, replicasChangedMeanwhile()
		}
		return nil, internal(err)
	}
	updated, err := s.c.read.Deployment(s.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	return updated, nil
}

// withoutPinnedGPUs is a PD placement with every unit's pinned cards
// dropped: the platform picks cards when it places the units.
func withoutPinnedGPUs(pd *planning.PDPlacement) *planning.PDPlacement {
	out := *pd
	out.Roles = map[string]planning.PDRole{}
	for name, role := range pd.Roles {
		units := slices.Clone(role.Units)
		for i := range units {
			units[i].GPUIndexes = nil
			followers := slices.Clone(units[i].Followers)
			for j := range followers {
				followers[j].GPUIndexes = nil
			}
			units[i].Followers = followers
		}
		role.Units = units
		out.Roles[name] = role
	}
	return &out
}
