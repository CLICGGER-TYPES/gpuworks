package deployment

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// settleImageVendor makes the vendor of the image an automatic request names
// the request's vendor (ADR 0019, 2026-12-04 amendment): a deployment runs
// one image, built for one vendor, and when the platform picks the nodes it
// does not pick another vendor's. The vendor is the one the image's catalog
// row implies (planning.LoadImageVendor); an image outside the catalog, or
// one whose framework implies none, leaves the request as it is. It is set as
// target_vendor, so every later step that reads the request's requirements -
// the evaluation's eligible nodes, the single-node pick, the multi-node and PD
// unit picks, the stored requirements the controller's pool reads - reads it.
//
// A vendor the request states that is not the image's is refused
// (NODE_REQUIREMENTS_INVALID, naming both), not overridden either way. A
// manually placed request is the deployer's choice and is left alone: another
// vendor's image only warns there (decision 4). So is a target_vendor that is
// not a vendor, which its own check reports.
//
// It reads the image's catalog row once. A refusal is KindInvalid; a failed
// read is KindInternal.
func (s *Service) settleImageVendor(req *dto.DeployRequest) error {
	if !IsAutomaticPlacement(req) {
		return nil
	}
	return s.takeImageVendor(req)
}

// SettleEditedImageVendor is settleImageVendor for an edit of dep that
// changes its image (ADR 0019, 2026-12-04 amendment, point 5). The edit
// request carries the vendor dep stored as its target_vendor (an edit cannot
// change it, wherever it came from), so under automatic placement an image of
// another vendor is refused, and a deployment that stored no vendor (one
// created before the vendor was written at create) takes the image's. An edit
// that keeps the image changes nothing here: a deployment keeps running where
// its stored requirements place it.
//
// reqs are the deployment's stored requirements; the result is them with the
// vendor the edit settled, which a multi-node or PD deployment keeps (a
// single-node one reads its requirements from the request, which carries the
// vendor as its target_vendor).
func (s *Service) SettleEditedImageVendor(req *dto.DeployRequest, dep *store.Deployment, reqs map[string][]string) (map[string][]string, error) {
	image := strings.TrimSpace(req.Image)
	if dep == nil || image == "" || image == strings.TrimSpace(dep.Image) {
		return reqs, nil
	}
	auto, err := editPlacedAutomatically(req, dep)
	if err != nil {
		return nil, invalid(err)
	}
	if !auto {
		return reqs, nil
	}
	if err := s.takeImageVendor(req); err != nil {
		return nil, err
	}
	return planning.WithVendor(reqs, req.TargetVendor), nil
}

// editPlacedAutomatically says whether the platform places the deployment an
// edit leaves: for a single-node one, the placement mode the edit states; for
// a multi-node or PD one, whose units the controller picks again, its own
// (store.Deployment.UnitsAuto).
func editPlacedAutomatically(req *dto.DeployRequest, dep *store.Deployment) (bool, error) {
	if dep.NNodes > 1 {
		return dep.UnitsAuto, nil
	}
	pd, err := placementPD(req)
	if err != nil {
		return false, err
	}
	if pd == nil {
		return IsAutomaticPlacement(req), nil
	}
	return dep.UnitsAuto, nil
}

func (s *Service) takeImageVendor(req *dto.DeployRequest) error {
	stated := accelerator.NormalizeVendor(req.TargetVendor)
	if strings.TrimSpace(req.TargetVendor) != "" && stated == "" {
		return nil
	}
	vendor, err := planning.LoadImageVendor(s.d.Store, req.Image)
	if err != nil {
		return internal(err)
	}
	if vendor == "" {
		return nil
	}
	named := req.NodeRequirements[nodelabel.KeyVendor]
	if (stated != "" && stated != vendor) || slices.ContainsFunc(named, func(value string) bool { return accelerator.NormalizeVendor(value) != vendor }) {
		statedVendors := named
		if stated != "" && stated != vendor {
			statedVendors = []string{stated}
		}
		detail := "the image " + strings.TrimSpace(req.Image) + " is for " + vendor + ", but the request states vendor " + strings.Join(statedVendors, ", ") + "; an automatic placement runs the image's vendor - name that vendor, or none"
		return invalid(productError(messages.ErrorNodeRequirementsInvalid, detail, map[string]any{"detail": detail}))
	}
	req.TargetVendor = vendor
	return nil
}
