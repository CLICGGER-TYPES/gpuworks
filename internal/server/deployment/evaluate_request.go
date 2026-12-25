package deployment

import (
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// collectEvaluationRequestErrors runs every independent request rule in order.
// Some rules also normalize defaults; keep those effects before template and
// launch resolution, even when an earlier rule already found a field error.
// edited is the stored deployment the draft edits (editedDeployment), nil
// for a new one.
func (s *Service) collectEvaluationRequestErrors(req *dto.DeployRequest, edited *store.Deployment, errs *evaluateFieldErrors) map[string][]string {
	errs.add("replicas", ValidateEditedReplicaShape(req, edited))
	errs.add("start_timeout_sec", ValidateStartTimeout(req))
	errs.add("container_resources", ValidateContainerResources(req))
	errs.add("health_check_threshold_sec", ValidateHealthCheckThreshold(req))
	_, pdErr := s.preparePDDeployRequest(req, "")
	errs.add(fieldPDPlacement, pdErr)
	_, placementErr := planning.ParsePlacement(req.Placement)
	errs.add("placement", placementErr)
	reqs, reqsErr := requestRequirements(req)
	if !errs.add("node_requirements", reqsErr) {
		errs.add("node_requirements", s.validateRequestNodes(req, reqs))
	}
	_, strategyErr := planning.PlacementStrategyOf(req.PlacementStrategy)
	errs.add("placement_strategy", strategyErr)
	return reqs
}

// editedDeployment is the stored deployment an evaluation previews an edit
// of, when the replica rule needs it (a multi-node draft); nil otherwise. As
// for the launch base (evaluationLaunchBase), a deployment that is gone is
// previewed as a new one, and any other read error is the caller's to fail
// on. The stored and the edited node counts agree: nnodes is locked on edit.
func (s *Service) editedDeployment(editing uint, req *dto.DeployRequest) (*store.Deployment, error) {
	if editing == 0 || req.NNodes <= 1 {
		return nil, nil
	}
	dep, err := s.d.Store.GetDeployment(editing)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return dep, err
}

// evaluationLaunchRequest is the DTO boundary shared by the displayed plan
// and per-card eligibility. All command/platform facts are resolved afterward
// by planning; this layer never constructs Params or command fragments.
func evaluationLaunchRequest(env evaluatePlanEnv, node *store.Node) planning.LaunchRequest {
	req := env.request
	selection := snapshotTemplateSelection(env.selection, env.response.Image)
	selection.ExtraArgs = env.templateResidual
	return planning.LaunchRequest{
		StartTimeoutSec: req.StartTimeoutSec,
		Preview:         true, AllowUnresolvedImage: true, ExcludeDeploymentID: env.excludeDeployment, Engine: env.engine.Name(), Model: env.model, Node: node,
		Selection: selection, Placement: env.placement, Quick: env.quick, ExtraArgs: env.userExtraArgs,
		Topology:   planning.DistTopology{NNodes: max(req.NNodes, 1), Role: "standalone"},
		Source:     planning.LaunchSourceFromRequest(env.response.Image, env.requestOverrides, RequestResourceLayer(req)),
		ModelMount: env.modelMount, ComponentMounts: env.componentMounts,
		ServedName: env.servedName, Sleepable: req.Sleepable, PriorityScheduling: requestsPriorityScheduling(req), YieldPolicy: requestYield(req.YieldPolicy), ExplainHolders: true, Tenant: env.tenant,
		MasterAddr: req.MasterAddr, MasterPort: req.MasterPort,
		VRAMLimitBytes: requestVRAMLimitBytes(req), PartitionBackend: req.PartitionBackend,
		RuntimeImageCached: env.nodeImageCached, APIContract: selection.APIContract,
		ModelRules: store.SourceRules{Pinned: store.StoragePins(req.NodeRequirements)},
	}
}

// evaluateTemplateSelection resolves the template for the preview. A placement
// the server refused still previews form facts: an unnamed spec keeps its
// candidate predicates for the node list, and a named spec resolves without a
// partial hardware pin.
func (s *Service) evaluateTemplateSelection(req *dto.DeployRequest, hardware templateHardware, placementFailed bool) (templateSelection, error) {
	if !placementFailed || req.TemplateID == 0 {
		return s.applyTemplateDefaults(req, hardware)
	}
	if strings.TrimSpace(req.TemplateSpecName) != "" {
		// The named contract resolves independently of a partial pin.
		return s.applyTemplateDefaults(req, templateHardware{})
	}
	model, err := s.loadTemplateModel(req.TemplateID)
	if err != nil {
		return templateSelection{}, err
	}
	if _, err := decodeUnsupported(*model); err != nil {
		return templateSelection{}, err
	}
	_, candidates, _, err := matchingSpecCandidates(*model, req.TemplateSpecSource, "", req.Engine, req.Scenario, 0)
	if err != nil {
		return templateSelection{}, err
	}
	return templateSelection{Model: model, CandidateSpecs: candidates}, nil
}

// featurePreviewModel is the model identity the preview reads without
// registering artifacts: a refused placement must never persist weights.
func (s *Service) featurePreviewModel(id uint, selection templateSelection) (*store.Model, error) {
	if id != 0 {
		return s.d.Store.GetModel(id)
	}
	if selection.Model != nil {
		return &store.Model{Arch: selection.Model.Architecture}, nil
	}
	return nil, store.ErrNotFound
}
