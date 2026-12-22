package deployment

import (
	"context"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	placementrule "gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func requestVRAMLimitBytes(req *dto.DeployRequest) int64 {
	return int64(req.VRAMLimitGiB * (1 << 30))
}

// launchPreflight is the launch a create resolves before it registers a model
// or acquires an image: on the node it names, with the per-node card count
// its stated parallelism asks for. Create runs it to refuse a request no node
// could launch, and Evaluate runs the same step on the same inputs, so a draft
// the create would refuse here is a blocking field error in the preview - the
// scheduler may place a memory-limited draft on fewer cards than it states,
// and only this step measures the request against its own statement.
type launchPreflight struct {
	rankChecks        rankPreflightChecks
	modelMount        string
	componentMounts   []proto.MountSpec
	placement         planning.Placement
	input             deploy.ResolveLaunchInput
	imageCapabilities imageCapabilitiesResolver
}

// prepareLaunchPreflight assembles the preflight from a normalized request and
// its create materialization (materializeCreateLaunch). dp is the request's
// placement data-parallel degree; profileNode is the node it names (nil for an
// automatic draft no node was picked for yet). It reads the deployment policy
// and the components' model files on profileNode, nothing per fleet node.
func (s *Service) prepareLaunchPreflight(ctx context.Context, eng deploy.Engine, req *dto.DeployRequest, selection templateSelection, launch deploy.Materialized, dp int, targetVendor string, profileNode *store.Node, pdReq *pdRequest) (launchPreflight, error) {
	var out launchPreflight
	out.modelMount, out.componentMounts = previewComponentMounts(s.d.Store, selection.Components, profileNode)
	placement, err := requestPlacement(req)
	if err != nil {
		return out, err
	}
	out.placement = placement
	nnodes := req.NNodes
	if nnodes <= 0 {
		nnodes = 1
	}
	parallel := placement.Parallelism(nnodes)
	parallel.DP = dp
	perNode, err := parallelGPUsPerNode(parallel)
	if err != nil {
		return out, err
	}
	if resolver := templatePlacementResolver(selection.Placement); nnodes > 1 && len(placement.GPUIndexes) > 0 && resolver != "" && pdReq == nil {
		out.rankChecks.variables = make(map[string]map[string]any, nnodes)
		for _, uuid := range req.NodeUUIDs {
			node, err := s.d.Store.NodeWithGPUs(uuid)
			if err != nil {
				return out, err
			}
			if err := planning.CardsOnNode(placement, node); err != nil {
				return out, err
			}
			variables, err := planning.ResolveRankPlacement(ctx, node, placement, placement.GPUIndexes, parallel, resolver)
			if err != nil {
				return out, err
			}
			out.rankChecks.variables[uuid] = variables
		}
		if placementrule.UsesLaunchParallelism(resolver) {
			out.rankChecks.verify = func(node *store.Node, resolved deploy.ResolvedLaunch) error {
				return planning.VerifyRankTopology(eng.Name(), resolved, parallel, node)
			}
		}
	}
	params := deploy.Params{
		ModelPath: out.modelMount, ServedName: req.ServedName, APIPort: planning.PreviewAPIPort, MetricsPort: planning.PreviewMetricsPort, MetricsPortSeparate: inferenceapi.SeparateMetricsPort(selection.APIContract),
		AssignedGPUs: perNode, TensorParallel: parallel.TP, PipelineParallel: parallel.PP, Sleepable: req.Sleepable, PriorityScheduling: requestsPriorityScheduling(req), Quick: launch.Quick,
		TemplateArgs: launch.TemplateResidual, TemplateEnv: selection.Env, ExtraArgs: launch.UserResidual,
		Vendor: targetVendor, NNodes: nnodes, MasterAddr: req.MasterAddr, MasterPort: req.MasterPort,
		VRAMLimitBytes: requestVRAMLimitBytes(req), PartitionBackend: req.PartitionBackend,
	}
	if profileNode != nil {
		// The bind address the launch will use, so the preflight resolves the
		// same command (planning.PlanLaunch sets it from the node too).
		params.Host = deploy.RuntimeBindHost(profileNode.RuntimeDriver)
		params.RuntimeDriver = profileNode.RuntimeDriver
	}
	out.imageCapabilities = func(image string) deploy.ImageCapabilities {
		return planning.ImageCapabilitiesOf(s.d.Store, image)
	}
	params.ImageCapabilities = out.imageCapabilities(req.Image)
	params.ImageKV = params.ImageCapabilities.KVOffload
	pdReq.preflight(&params)
	out.input = deploy.ResolveLaunchInput{
		StartTimeoutSec: req.StartTimeoutSec, DefaultStartTimeoutSec: s.d.Store.DeploymentPolicy().StartTimeoutSec, TemplateStartTimeoutSec: selection.startTimeoutSec(),
		Engine: eng, Params: params, Image: req.Image,
		Entrypoint: selection.Entrypoint, PreStartArgv: selection.PreStartArgv,
		PreStartScript: selection.PreStartScript, RuntimeAssets: selection.Assets,
		ComponentMounts: out.componentMounts, APIContract: selection.APIContract,
		TemplateShmBytes: selection.shmBytes(), TemplateMemlockUnlimited: selection.memlockUnlimited(), TemplateDockerArgs: selection.dockerArgs(), TemplateDockerBridge: selection.dockerBridge(),
		TemplateDirs:    selection.Dirs,
		AllowUnresolved: true,
	}
	if nnodes > 1 {
		out.input.Resources = deploy.ResourceLayers{
			Deployment: RequestResourceLayer(req),
			Template:   selection.resourceLayer(),
			Site:       planning.SiteResourceDefault(s.d.Store.ContainerResourcePolicy()),
		}
	}
	return out, nil
}

// run resolves the preflight on profileNode and every distributed or PD rank
// node, each with the image imageFor resolves for it.
func (p launchPreflight) run(req *dto.DeployRequest, selection templateSelection, profileNode *store.Node, distNodes []*store.Node, pdReq *pdRequest, imageFor rankImageResolver, rankVariables []map[string]any) error {
	return preflightCreateRuntimes(p.input, req.ContainerOverrides, selection.Components, p.modelMount, profileNode, distNodes, pdReq, imageFor, p.imageCapabilities, deploy.CatalogSelection{Placement: selection.Placement}, rankVariables, &p.rankChecks)
}

func (p *launchPreflight) setServedName(req *dto.DeployRequest, servedName string) {
	if p.input.Params.ServedName == "" && servedName != "" {
		p.input.Params.ServedName = servedName
		namedAfterModelMount(req, &p.input.Params.Quick)
	}
}

// evaluateLaunchPreflight runs the create's launch preflight on an evaluated
// draft: the create materialization of the same request, the same placement
// data-parallel degree, and the same nodes - the draft's node, or its ranks
// for a multi-node draft. selection is the template selection as the create
// sees it at this step, before the model binds its components and API
// contract. The rank images are the ones the evaluation already resolved
// (resp.RankCommands), so this step reads no image catalog of its own. An edit
// uses the same stored base as the earlier preview; otherwise unchanged form
// fields would conflict with newly supplied extra_args in this final check.
func (s *Service) evaluateLaunchPreflight(ctx context.Context, eng deploy.Engine, req *dto.DeployRequest, selection templateSelection, targetVendor string, profileNode *store.Node, rankNodes []*store.Node, resp *dto.EvaluateResponse, base *editLaunchBase, rankVariables []map[string]any, servedName string) error {
	draft := cloneRequest(*req)
	storedDistributed := base.stored() != nil && draft.NNodes > 1
	materialization := selection
	if !storedDistributed {
		// Create defers contract-derived defaults until model resolution. The
		// preflight still needs the template's own contract for its launch ports.
		materialization.APIContract = nil
	}
	launch, err := materializeDeployRequestWithBase(eng.Name(), &draft, materialization, requestTargetCards(profileNode, &draft), s.requestEngineVersion(eng.Name(), &draft, selection, targetVendor, profileNode), base)
	if err != nil {
		return err
	}
	dp, err := deploy.PlacementDataParallel(eng.Name(), launch.Quick.DP, launch.TemplateResidual, launch.UserResidual)
	if err != nil {
		return err
	}
	var distNodes []*store.Node
	if draft.NNodes > 1 {
		distNodes = rankNodes
	}
	preflight, err := s.prepareLaunchPreflight(ctx, eng, &draft, selection, launch, dp, targetVendor, profileNode, nil)
	if err != nil {
		return err
	}
	preflight.setServedName(req, servedName)
	preflight.rankChecks.keepMissingTransport = s.keepMissingTransportEnv(base.stored(), draft.NodeUUIDs)
	images := make(map[string]string, len(resp.RankCommands))
	for _, rank := range resp.RankCommands {
		images[rank.NodeUUID] = rank.Image
	}
	imageFor := func(node *store.Node) string {
		if image, ok := images[node.UUID]; ok && image != "" {
			return image
		}
		return s.rankImage(eng.Name(), selection, draft.Image, node).Image
	}
	return preflight.run(&draft, selection, profileNode, distNodes, nil, imageFor, rankVariables)
}

// PreflightDistributedEdit validates the command the edited deployment would
// use on every rank before the API plans or persists the change.
func (s *Service) PreflightDistributedEdit(ctx context.Context, dep *store.Deployment, req *dto.DeployRequest, eng deploy.Engine, launch deploy.Materialized, snapshot deploy.CatalogSelection, model *store.Model) error {
	dp, err := deploy.PlacementDataParallel(eng.Name(), launch.Quick.DP, launch.TemplateResidual, launch.UserResidual)
	if err != nil {
		return err
	}
	draft := cloneRequest(*req)
	if strings.TrimSpace(draft.Image) == "" {
		draft.Image = dep.Image
	}
	draft.ServedName = editServedName(draft.ServedName, dep.ServedName)
	selection := restoreTemplateSelection(snapshot)
	stored := distributedLaunch{engine: eng, launch: launch, selection: selection, model: model, editing: dep.ID}
	nodes, variables, err := s.prepareDistributedTemplateRequest(ctx, &draft, dp, stored)
	if err != nil {
		return err
	}
	preflight, err := s.prepareLaunchPreflight(ctx, eng, &draft, selection, launch, dp, draft.TargetVendor, nodes[0], nil)
	if err != nil {
		return err
	}
	preflight.rankChecks.keepMissingTransport = s.keepMissingTransportEnv(dep, draft.NodeUUIDs)
	imageFor := func(node *store.Node) string {
		return s.rankImage(eng.Name(), selection, draft.Image, node).Image
	}
	if err := preflight.run(&draft, selection, nodes[0], nodes, nil, imageFor, variables); err != nil {
		return err
	}
	*req = draft
	return nil
}

// keepMissingTransportEnv leaves a stored multi-node deployment's already
// missing cross-host transport variable alone during an edit that keeps its
// nodes, while still enforcing it for creates, changed node lists, and edits
// that clear a variable the stored deployment already carried.
func (s *Service) keepMissingTransportEnv(dep *store.Deployment, nodeUUIDs []string) func(string) bool {
	if dep == nil || !s.keepsStoredNodes(dep.ID, nodeUUIDs) {
		return nil
	}
	var storedEnv map[string]string
	if strings.TrimSpace(dep.ContainerOverrides) != "" {
		if overrides, err := deploy.DecodeContainerOverrides([]byte(dep.ContainerOverrides)); err == nil {
			storedEnv = overrides.Env
		}
	}
	return func(envKey string) bool {
		return strings.TrimSpace(storedEnv[envKey]) == ""
	}
}

// A distributed create can normally wait for its named nodes. Test each unpinned rank's
// declared layout on unloaded inventory: capacity can become available,
// but waiting cannot change a fixed topology or grant operator consent.
func (c *createState) checkUnpinnedRankPlacement(imageFor rankImageResolver) error {
	resolver := templatePlacementResolver(c.selection.Placement)
	if c.req.NNodes < 2 || c.pdReq != nil || len(c.placement.GPUIndexes) > 0 || resolver == "" {
		return nil
	}
	model, preview, err := c.templateModelForPlanning()
	if err != nil {
		return err
	}
	version := c.s.requestEngineVersion(c.eng.Name(), c.req, preview, c.targetVendor, c.profileNode)
	materialized, err := materializeDeployRequest(c.eng.Name(), c.req, preview, requestTargetCards(c.profileNode, c.req), version)
	if err != nil {
		return err
	}
	preview.ExtraArgs = materialized.TemplateResidual
	quick := materialized.Quick
	servedName := distributedServedName(c.req, model, &quick)
	group, err := c.s.ComputeGroup(c.distNodes)
	if err != nil {
		return err
	}
	overrides, err := RequestContainerOverrides(c.req.ContainerOverrides)
	if err != nil {
		return err
	}
	build := c.s.poolLaunch(c.req, c.eng, model, preview, c.placement, quick, materialized.UserResidual, servedName, c.modelMount, c.componentMounts, overrides)
	for rank, target := range c.distNodes {
		node, err := c.s.d.Store.NodeWithGPUs(target.UUID)
		if err != nil {
			return err
		}
		launch, layer, err := build(node)
		if err != nil {
			return err
		}
		launch.Source.Image = imageFor(node)
		launch.MasterAddr, launch.MasterPort = c.req.MasterAddr, c.req.MasterPort
		launch.Topology = planning.PreviewRankTopology(c.req.NNodes, rank, group.Ranks[node.ID])
		_, refusal, err := planning.PlanTemplateLaunch(c.ctx, c.s.d.Store, c.s.networks(), node, launch.UnloadedPreview(), layer)
		if err != nil {
			return err
		}
		if refusal != nil && refusal.Code == scheduler.ReasonPlacementRejected {
			detail, _ := refusal.Params["detail"].(string)
			return messages.TemplateRankRejected(node.DisplayName(), detail)
		}
	}
	return nil
}
