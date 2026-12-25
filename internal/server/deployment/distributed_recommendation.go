package deployment

import (
	"context"
	"errors"
	"math"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func needsDistributedRecommendation(req *dto.DeployRequest, autoPlaced bool) bool {
	if req.NNodes <= 1 || autoPlaced {
		return false
	}
	p, err := requestPlacement(req)
	// Cards the operator pinned decide the layout: the degrees left out are
	// derived from them (nodeParallelism), not searched over free cards,
	// which could leave some of the pinned cards idle (GWKS-589).
	return err == nil && p.PD == nil && len(p.GPUIndexes) == 0 && (p.TP <= 0 || p.PP <= 0)
}

// rankRefusal is why one rank cannot run a candidate layout: a scheduler
// refusal code or a messages.RecommendationReason, with that reason's params.
type rankRefusal struct {
	node   string
	reason string
	params map[string]any
	cause  error
}

func (r *rankRefusal) Error() string {
	if r.cause != nil {
		return r.node + ": " + r.reason + ": " + r.cause.Error()
	}
	return r.node + ": " + r.reason
}

// The reason's params stay apart from node and reason: a scheduler reason
// may carry a reason or node param of its own.
func (r *rankRefusal) productError() error {
	params := map[string]any{"node": r.node, "reason": r.reason}
	if len(r.params) > 0 {
		params["reason_params"] = r.params
	}
	return productError(messages.ErrorDistributedParallelismUnavailable, "cannot recommend parallelism: "+r.Error(), params)
}

// Only drafts with an unstated degree come here. Fixed placements and edits
// keep their existing admission and may wait for cards at launch time.
func (s *Service) recommendDistributed(ctx context.Context, req *dto.DeployRequest, dp int, eng deploy.Engine, launch deploy.Materialized, selection templateSelection, model *store.Model) ([]*store.Node, []map[string]any, error) {
	// The trials judge the placement as planning does (requestPlacement below),
	// not as parsed here.
	nodes, _, err := s.distributedNodes(req, 0)
	if err != nil {
		return nil, nil, err
	}
	p, err := requestPlacement(req)
	if err != nil {
		return nil, nil, err
	}
	resolver := templatePlacementResolver(selection.Placement)
	fallback := func() ([]*store.Node, []map[string]any, error) {
		overrides, _ := RequestContainerOverrides(req.ContainerOverrides)
		source := resolver
		if !deploy.UsesDistributedTemplateTP(eng.Name(), deploy.CommandMode(overrides.CommandMode)) {
			source = ""
		}
		if source != "" {
			for i, node := range nodes {
				if node.GPUs == nil {
					withGPUs, err := s.d.Store.NodeWithGPUs(node.UUID)
					if err != nil {
						return nodes, nil, err
					}
					nodes[i] = withGPUs
				}
			}
		}
		variables, err := setTemplateParallelism(ctx, req, nodes, p, dp, source)
		return nodes, variables, err
	}

	group, err := s.prepareRankNetwork(req, nodes)
	if err != nil {
		// A fixed layout reports its parallelism before the rank network.
		if _, cause := nodeParallelism(nodes, p, dp); cause != nil {
			return nil, nil, cause
		}
		return nil, nil, err
	}
	// A draft the trials cannot plan for a reason another check owns keeps
	// the node-derived default, and that check reports the input as it does
	// for a fixed layout: weights of unknown size, a container override, an
	// image a node cannot run, or a partition backend a node cannot use.
	overrides, overrideErr := RequestContainerOverrides(req.ContainerOverrides)
	if overrideErr != nil || model.WeightBytes <= 0 && (selection.Spec == nil || max(selection.Spec.WeightBytes, selection.Spec.RuntimeWeightBytes) <= 0) {
		return fallback()
	}
	ranks := make([]planning.LaunchRequest, 0, len(nodes))
	capacity := math.MaxInt
	peers := planning.GroupPeers(nodes, group)
	quick := launch.Quick
	servedName := distributedServedName(req, model, &quick)
	for i, n := range nodes {
		if err := ctx.Err(); err != nil {
			return nodes, nil, err
		}
		node, err := s.d.Store.NodeWithGPUs(n.UUID)
		if err != nil {
			return nodes, nil, err
		}
		nodes[i] = node
		image := s.rankImage(eng.Name(), selection, req.Image, node)
		backend, backendErr := ResolvePartitionBackend(node, req.VRAMLimitGiB, req.PartitionBackend)
		if image.Blocking || backendErr != nil {
			return fallback()
		}
		capacity = min(capacity, len(node.OwnedGPUs()))
		mount, components := previewComponentMounts(s.d.Store, selection.Components, node)
		rank := evaluationLaunchRequest(evaluatePlanEnv{
			request: req, response: &dto.EvaluateResponse{Image: image.Image}, engine: eng, model: model,
			selection: selection, placement: p, quick: quick, userExtraArgs: launch.UserResidual,
			templateResidual: launch.TemplateResidual, servedName: servedName, requestOverrides: overrides,
			modelMount: mount, componentMounts: components,
		}, node)
		rank.Topology = planning.PreviewRankTopology(req.NNodes, i, group.Ranks[node.ID])
		rank.Topology.Peers = peers
		rank.ModelRules.SaveTo = s.previewSaveToStorageID(req.ModelSource, model, node)
		rank.PartitionBackend = backend
		rank.ImplicitServedName = s.implicitServedName(node)
		// Holder explanations only word a refusal; a trial needs the verdict.
		rank.ExplainHolders = false
		ranks = append(ranks, rank)
	}
	layers := 0
	if cfg := planning.LoadConfig(model); cfg != nil {
		layers = cfg.NumHiddenLayers
	}
	hint := planning.ParallelismSpec{TP: p.TP, PP: p.PP, DP: dp, NNodes: req.NNodes}
	// The search keeps only the last candidate's error. A scheduler refusal
	// or a failure of the server's own outranks a launch check, wherever it
	// came in the search.
	var refused *rankRefusal
	var failed error
	var commandConflict error
	var accepted map[planning.ParallelismSpec][]map[string]any
	if resolver != "" {
		accepted = make(map[planning.ParallelismSpec][]map[string]any)
	}
	spec, err := planning.PlanDistributedParallelism(ctx, hint, capacity, layers, ranks[0].Selection.PlacementResolver() != "", func(candidate planning.ParallelismSpec) (planning.DistributedTrial, error) {
		trial, variables, err := s.trialDistributedRanks(ctx, ranks, candidate, accepted != nil)
		if err == nil && accepted != nil {
			accepted[candidate] = variables
		}
		var refusal *rankRefusal
		var unresolved *planning.LaunchResolveError
		var product *messages.ProductError
		switch {
		case errors.As(err, &product) && product.Code() == messages.ErrorDistributedTemplateTPMismatch:
			if product.Params()["source"] == "command" {
				commandConflict = err
			}
		case errors.As(err, &refusal):
			refused = refusal
		case err != nil && !errors.As(err, &unresolved):
			failed = err
		}
		return trial, err
	})
	switch {
	case err == nil:
		setDistributedDegrees(req, spec.TP, spec.PP)
		return nodes, accepted[spec], nil
	case ctx.Err() != nil:
		return nodes, nil, ctx.Err()
	case failed != nil:
		return nodes, nil, failed
	case commandConflict != nil:
		return nodes, nil, commandConflict
	case refused != nil:
		return nodes, nil, refused.productError()
	case errors.Is(err, planning.ErrNoDistributedLayout):
		// Keep the original capacity and divisibility errors on their fields.
		if _, cause := nodeParallelism(nodes, p, dp); cause != nil {
			return nodes, nil, cause
		}
		return nodes, nil, (&rankRefusal{node: nodeNames(nodes), reason: messages.RecommendationReasonNoLayout}).productError()
	}
	// Every candidate failed a launch check the platform runs for any layout
	// - a hand-written command whose degrees match none of them, say. The
	// draft keeps the node-derived default and that check reports it as it
	// does for a fixed layout.
	return fallback()
}

// trialDistributedRanks plans candidate on every rank. A rank that refuses
// moves to the front of ranks: a node short of cards for one layout is the
// likeliest to refuse the next, larger one, so later trials stop at it first.
func (s *Service) trialDistributedRanks(ctx context.Context, ranks []planning.LaunchRequest, candidate planning.ParallelismSpec, collectVariables bool) (planning.DistributedTrial, []map[string]any, error) {
	result := planning.DistributedTrial{Preference: math.MaxInt64}
	var variables []map[string]any
	if collectVariables {
		variables = make([]map[string]any, len(ranks))
	}
	for i, rank := range ranks {
		if err := ctx.Err(); err != nil {
			return planning.DistributedTrial{}, nil, err
		}
		rank.Placement.TP, rank.Placement.PP = candidate.TP, candidate.PP
		node := rank.Node.DisplayName()
		plan, refusal, err := planning.PlanTemplateLaunch(ctx, s.d.Store, s.networks(), rank.Node, rank, rank.Selection)
		if failure := plan.Output.PlacementError; failure != nil && plan.Output.Placement.Reason == "" {
			return planning.DistributedTrial{}, nil, messages.TemplateResolverFailure(rank.Node.UUID, failure)
		}
		if err != nil {
			return planning.DistributedTrial{}, nil, err
		}
		if refusal != nil {
			promoteRank(ranks, i)
			return planning.DistributedTrial{}, nil, &rankRefusal{node: node, reason: refusal.Code, params: refusal.Params}
		}
		// A catalog placement can still reject the GPU set the scheduler chose.
		if plan.Output.PlacementError != nil {
			promoteRank(ranks, i)
			return planning.DistributedTrial{}, nil, &rankRefusal{node: node, reason: scheduler.ReasonPlacementRejected, cause: plan.Output.PlacementError}
		}
		if collectVariables {
			variables[rank.Topology.NodeRank] = plan.LaunchInput.PlacementVariables
		}
		result.Preference = min(result.Preference, plan.Output.Result.Plan.Preference)
		result.ContextShort = result.ContextShort || plan.Output.ContextShort()
	}
	return result, variables, nil
}

func promoteRank(ranks []planning.LaunchRequest, i int) {
	refusing := ranks[i]
	copy(ranks[1:i+1], ranks[:i])
	ranks[0] = refusing
}

func nodeNames(nodes []*store.Node) string {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.DisplayName()
	}
	return strings.Join(names, ", ")
}
