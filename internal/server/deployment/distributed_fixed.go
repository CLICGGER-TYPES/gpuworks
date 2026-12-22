package deployment

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// fixedDistributedRankVariables resolves the rank groups the scheduler would
// use for a fixed width. If the live plan cannot pick a group, try the same
// request with existing placements removed so a busy node can still queue it.
func (s *Service) fixedDistributedRankVariables(ctx context.Context, req *dto.DeployRequest, draft distributedLaunch, overrides deploy.ContainerOverrides, nodes []*store.Node, group netplan.Group, parallel planning.ParallelismSpec, perNode int) ([]map[string]any, error) {
	p, err := requestPlacement(req)
	if err != nil {
		return nil, err
	}
	quick := draft.launch.Quick
	servedName := distributedServedName(req, draft.model, &quick)
	resolver := templatePlacementResolver(draft.selection.Placement)
	peers := planning.GroupPeers(nodes, group)
	variables := make([]map[string]any, len(nodes))
	for i, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cards := node.OwnedGPUs(); len(cards) == perNode {
			// The width requires every owned card. A scheduler's refusal
			// for another constraint does not make that GPU group unknown.
			variables[i], err = planning.DistributedTemplateOnAllCards(ctx, resolver, node, cards, parallel)
			if err != nil {
				return nil, err
			}
			continue
		}
		image := s.rankImage(draft.engine.Name(), draft.selection, req.Image, node)
		backend, err := ResolvePartitionBackend(node, req.VRAMLimitGiB, req.PartitionBackend)
		if err != nil {
			return nil, err
		}
		mount, components := previewComponentMounts(s.d.Store, draft.selection.Components, node)
		rank := evaluationLaunchRequest(evaluatePlanEnv{
			request: req, response: &dto.EvaluateResponse{Image: image.Image}, engine: draft.engine, model: draft.model,
			excludeDeployment: draft.editing, selection: draft.selection, placement: p, quick: quick,
			templateResidual: draft.launch.TemplateResidual, userExtraArgs: draft.launch.UserResidual,
			servedName: servedName, requestOverrides: overrides, modelMount: mount, componentMounts: components,
		}, node)
		rank.Topology = planning.PreviewRankTopology(req.NNodes, i, group.Ranks[node.ID])
		rank.Topology.Peers = peers
		rank.PartitionBackend = backend
		rank.ModelRules.SaveTo = s.previewSaveToStorageID(req.ModelSource, draft.model, node)
		rank.ImplicitServedName = s.implicitServedName(node)
		rank.ExplainHolders = false
		variables[i], err = s.fixedRankVariables(ctx, rank)
		if err != nil {
			return nil, err
		}
	}
	return variables, nil
}

func (s *Service) fixedRankVariables(ctx context.Context, rank planning.LaunchRequest) (map[string]any, error) {
	for i, attempt := range []planning.LaunchRequest{rank, rank.UnloadedPreview()} {
		plan, err := planning.PlanLaunch(ctx, s.d.Store, s.networks(), attempt)
		if plan.Output.PlacementError != nil {
			if plan.Output.Placement.Reason != "" {
				return nil, messages.TemplateRankRejected(rank.Node.UUID, plan.Output.Placement.Reason)
			}
			return nil, messages.TemplateResolverFailure(rank.Node.UUID, plan.Output.PlacementError)
		}
		if plan.Output.Fits() {
			return plan.LaunchInput.PlacementVariables, err
		}
		if i == 1 {
			for _, rejected := range plan.Output.Result.Explain.Rejected {
				if reason, ok := rejected.Reason.Params["detail"].(string); rejected.Reason.Code == scheduler.ReasonPlacementRejected && ok {
					return nil, messages.TemplateRankRejected(rank.Node.UUID, reason)
				}
			}
			var unresolved *planning.LaunchResolveError
			if err != nil && !errors.As(err, &unresolved) {
				return nil, err
			}
		}
	}
	// No allocation for this width can be previewed. Keep the launch
	// variables symbolic until a rank can be placed.
	return nil, ctx.Err()
}
