package deployment

import (
	"reflect"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// rankImage resolves the runtime image a launch runs on one node: the catalog
// resolution of the requested (or template) image against that node's hardware.
// Evaluate shows it, create preflights and persists it, so every stage judges
// the image the launch will actually use rather than the request's raw field.
func (s *Service) rankImage(engine string, selection templateSelection, requested string, node *store.Node) deploy.ImageResolution {
	target := deploymentImageTarget(engine, "", node)
	target.Override = requested
	target.TrustedOverride = templateOwnsImage(selection, requested)
	return imagecatalog.Resolve(s.d.Store.ImageCatalogRepo(), target)
}

// admitImagePlatforms checks every concrete rank before downloads or model
// registration can start. An automatic deployment without a node waits until
// its placement is known. It returns the advisories of the images it admits,
// once each: what evaluate shows for the same ranks, so a create that skipped
// evaluate still gets them (GWKS-625).
func (s *Service) admitImagePlatforms(engine string, selection templateSelection, requested string, nodes []*store.Node) ([]messages.Warning, error) {
	var advisories []messages.Warning
	for _, node := range nodes {
		if node == nil {
			continue
		}
		resolution := s.rankImage(engine, selection, requested, node)
		if resolution.Blocking {
			code := messages.ErrorAcquisitionImageRequired
			params := map[string]any{"image": resolution.Image}
			if len(resolution.Warnings) > 0 {
				code = resolution.Warnings[0].Code
				for key, value := range resolution.Warnings[0].Params {
					params[key] = value
				}
			}
			params["node"] = node.UUID
			return nil, messages.NewProductError(code, "the runtime image is incompatible with the target node", params)
		}
		advisories = appendNewWarnings(advisories, resolution.Warnings...)
	}
	return advisories, nil
}

// appendNewWarnings appends each of more that out does not already hold, by
// code and params: ranks on like nodes resolve to the same advisory.
func appendNewWarnings(out []messages.Warning, more ...messages.Warning) []messages.Warning {
	for _, warning := range more {
		if !slices.ContainsFunc(out, func(held messages.Warning) bool {
			return held.Code == warning.Code && reflect.DeepEqual(held.Params, warning.Params)
		}) {
			out = append(out, warning)
		}
	}
	return out
}

// AdmitEditedImage judges an edit that changes the image a deployment runs or
// the nodes it is pinned to as a create judges them (admitImagePlatforms): on
// every node the edited request names - its node, its ranks' nodes, its PD
// units' nodes. A deployment placed automatically names none; where it lands
// is judged by the placement (planning.DriverFloorRefusal).
func (s *Service) AdmitEditedImage(engine, image string, req *dto.DeployRequest, dep *store.Deployment) error {
	uuids := append([]string(nil), pinnedNodeUUIDs(req)...)
	// Placement is locked and may be omitted from the edit.
	pd, err := planning.PDOf(dep.Placement)
	if err != nil {
		return err
	}
	if pd != nil {
		if err := deploy.ValidateImageMooncake(image, planning.ImageCapabilitiesOf(s.d.Store, image), &deploy.PDLaunch{Mode: pd.Mode}); err != nil {
			return invalid(err)
		}
		if mode, ok := pdmode.Lookup(pd.Mode); ok {
			uuids = append(uuids, pd.NodeUUIDs(mode)...)
		}
	}
	if len(uuids) == 0 {
		return nil
	}
	rows, err := s.d.Store.NodesByUUID(uuids)
	if err != nil {
		return err
	}
	nodes := make([]*store.Node, 0, len(rows))
	for i := range rows {
		nodes = append(nodes, &rows[i])
	}
	if _, err := s.admitImagePlatforms(engine, templateSelection{}, image, nodes); err != nil {
		return invalid(err)
	}
	return nil
}
