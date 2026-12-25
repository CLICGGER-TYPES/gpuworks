package deployment

import (
	"context"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// leavesNodeToServer reports whether req is an automatic single-node create
// that names no node.
func leavesNodeToServer(req *dto.DeployRequest) (bool, error) {
	if !IsAutomaticPlacement(req) || req.NNodes > 1 || strings.TrimSpace(req.NodeUUID) != "" {
		return false, nil
	}
	pd, err := placementPD(req)
	if err != nil {
		return false, err
	}
	return pd == nil, nil
}

// pickAutomaticNode lets an automatic single-node create name no node: it
// runs the evaluation the deploy form runs before it submits and names the
// node that evaluation picked, so an API client need not evaluate first. The
// create then re-validates the pick like any other, so a request that names
// its evaluated node behaves exactly as before. When the evaluation picks no
// node, a permanently impossible shape keeps the evaluation's admission
// refusal; temporary unavailability reports each candidate's reason.
func (s *Service) pickAutomaticNode(ctx context.Context, tenant store.TenantID, req *dto.DeployRequest) error {
	autoNode, err := leavesNodeToServer(req)
	if err != nil {
		return invalid(err)
	}
	if !autoNode {
		return nil
	}
	// The evaluation normalizes the request it previews; it works on a copy
	// so the create goes on from the request as it was sent.
	evalReq := dto.EvaluateRequest{DeployRequest: cloneRequest(*req)}
	out := &evaluation{tenant: tenant}
	s.evaluate(ctx, out, evalReq)
	if out.admissionErr != nil {
		return invalid(out.admissionErr)
	}
	if out.err != nil {
		// The evaluation refused the request itself; the create's own checks
		// below answer it with their usual error.
		return nil //nolint:nilerr // Creation performs its own validation when the optional placement evaluation cannot answer.
	}
	resp := out.resp
	if resp.SelectedNode != nil {
		req.NodeUUID = resp.SelectedNode.UUID
		if s.d.AfterAutomaticPick != nil {
			s.d.AfterAutomaticPick(req.NodeUUID)
		}
		return nil
	}
	if len(resp.Errors) > 0 {
		return nil // a field error: the create reports it as a wrong request
	}
	reasons := make([]string, 0, len(resp.Candidates))
	for _, candidate := range resp.Candidates {
		reasons = append(reasons, candidate.Reason.Code)
	}
	return conflict(productError(messages.ErrorAutomaticPlacementUnavailable, "no node satisfies the automatic placement", map[string]any{"candidates": len(resp.Candidates), "reasons": reasons}))
}
