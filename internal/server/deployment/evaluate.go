package deployment

import (
	"context"
	"errors"
	"maps"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/acquisition"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// persistCatalogWeight records the catalog spec's weight total on a legacy
// model row that has none. The estimator used this value for the preview it
// just computed; writing it here - once, at the boundary that knows both the
// row and the spec - is what lets planning stay a reader.
func (s *Service) persistCatalogWeight(model *store.Model, weightBytes int64) {
	if model == nil || model.ID == 0 || weightBytes <= 0 || model.WeightBytes > 0 || s.d.Store == nil {
		return
	}
	if err := s.d.Store.SetModelWeightBytes(model.ID, weightBytes); err != nil && s.d.Log != nil {
		s.d.Log.Warn("persist catalog weight bytes", "model", model.ID, "error", err)
	}
}

// evaluateSchemaVersion is the evaluate response contract version. It is
// bumped when a fixture-rendered shape changes meaning; within this plan it
// stays 1.
const evaluateSchemaVersion = 1

// Evaluate previews a create request for the deploy form: the launch it
// assembles, where it would run and what it would fetch. A rule the form can
// show beside a field is a field error in the preview (OK false); an error is
// returned only when nothing about the draft can be previewed. tenant is the
// caller's: a refusal names only its deployments among the holders of the
// cards (ADR 0099 decision 7).
func (s *Service) Evaluate(ctx context.Context, tenant store.TenantID, evaluateReq dto.EvaluateRequest) (dto.EvaluateResponse, error) {
	return s.EvaluateAs(ctx, Caller{Tenant: tenant}, evaluateReq)
}

// EvaluateAs obtains the account and tenant exclusively from authentication.
// Internal tenant-only previews cannot issue a community ticket.
func (s *Service) EvaluateAs(ctx context.Context, caller Caller, evaluateReq dto.EvaluateRequest) (dto.EvaluateResponse, error) {
	tenant := caller.Tenant
	scoped, err := s.forEvaluation(ctx, caller, &evaluateReq)
	out := &evaluation{tenant: tenant, account: caller.Account, err: err}
	if err == nil {
		defaultPlacementMode(&evaluateReq.DeployRequest)
		scoped.evaluate(ctx, out, evaluateReq)
	}
	if out.err != nil {
		if tenant != store.DefaultTenantID {
			return dto.EvaluateResponse{}, tenantRefusal(out.err)
		}
		return dto.EvaluateResponse{}, out.err
	}
	if tenant != store.DefaultTenantID {
		tenantEvaluateView(&out.resp)
	}
	// Read from the launch the caller is shown, after the tenant view.
	setSingleManualCommandDraft(&out.resp)
	return out.resp, nil
}

// evaluation is what an evaluation answers: the preview, or the error that
// stopped it before a preview meant anything. Each step that answers returns
// right after it.
type evaluation struct {
	// tenant is the caller's (Evaluate).
	tenant          store.TenantID
	account         uint
	ranks           []communityRank
	launches        []deploy.ResolveLaunchInput // of ranks, for deploymentRisks
	confirmedParams string
	resp            dto.EvaluateResponse
	err             error
	admissionErr    error
	checkErr        error
}

func (e *evaluation) answer(resp dto.EvaluateResponse) { e.resp = resp }

func (e *evaluation) fail(err error) { e.err = invalid(err) }

// fieldErrors answers resp with the field errors collected so far.
func (e *evaluation) fieldErrors(resp *dto.EvaluateResponse, errs *evaluateFieldErrors) {
	resp.OK = false
	resp.Errors = errs.items
	resp.Warnings = uniqueWarnings(resp.Warnings)
	e.answer(*resp)
}

// evaluate runs the preview's steps in order. A step that has answered (the
// field errors so far, or the error that stops the preview) returns false and
// ends the evaluation.
func (s *Service) evaluate(ctx context.Context, out *evaluation, evaluateReq dto.EvaluateRequest) {
	// The preview works on the create body itself: one request shape, so an
	// input that reaches the create (sleepable) cannot vanish from the preview.
	// Field-attributable validation failures are collected instead of refusing
	// the request: evaluation is the interactive endpoint, and the form keeps
	// the draft while it shows each error beside its control. Create refuses.
	r := &evaluateState{s: s, ctx: ctx, out: out, req: &evaluateReq.DeployRequest, errs: &evaluateFieldErrors{tenant: out.tenant},
		editing: evaluateReq.DeploymentID != 0, statedVendor: evaluateReq.TargetVendor}
	for _, step := range []func() bool{
		func() bool { return r.resolveEdited(evaluateReq.DeploymentID) },
		r.resolveTemplate,
		r.resolveEngineAndModel,
		r.materializeLaunch,
		r.listEligibleNodes,
		r.stopOnPlacementRefusal,
		r.prepareDistributed,
		r.placeAutomatically,
		r.resolveAcquisition,
		r.planRanks,
		r.finish,
	} {
		if !step() {
			return
		}
	}
}

// resolveEdited reads the deployment an edit previews in the caller's
// tenant. One of another tenant answers as a missing one does: an edit of
// nothing, with no stored launch to build on and no cards of its own to set
// aside (ADR 0099 decision 6); a preview never frees another tenant's
// cards or shows its settings.
func (r *evaluateState) resolveEdited(id uint) bool {
	if id == 0 {
		return true
	}
	tenant := r.s.d.Store.InTenant(r.out.tenant)
	dep, err := tenant.Deployment(id)
	switch {
	case err == nil:
		r.excludeDeployment = id
		if r.req.Placement != nil && len(r.req.Placement.GPUs) > 0 {
			var reqs map[string][]string
			if dep.NNodes <= 1 {
				reqs, err = tenant.DeploymentRequirements(id)
				if err != nil {
					r.out.err = internal(err)
					return false
				}
			}
			PreservePlanPin(dep, reqs, r.req)
		}
	case errors.Is(err, store.ErrNotFound):
	default:
		r.out.err = internal(err)
		return false
	}
	return true
}

// evaluateState is the evaluation state the steps share: what the steps so
// far have settled about the draft and a later step reads. The request is
// rewritten as the draft is normalized (its node, ranks, placement and
// partition backend), and the response is filled in as the steps go.
type evaluateState struct {
	s    *Service
	ctx  context.Context
	out  *evaluation
	req  *dto.DeployRequest
	errs *evaluateFieldErrors
	resp dto.EvaluateResponse
	// editing says the request previews an edit: it names a deployment.
	// excludeDeployment is that deployment when it is one of the caller's
	// tenant, whose own holdings do not count against it, and 0 otherwise
	// (resolveEdited); statedVendor is the target vendor as the request wrote
	// it.
	editing           bool
	excludeDeployment uint
	statedVendor      string
	storedMultiEdit   *store.Deployment
	// storedRecipe is the edited deployment when the preview runs the recipe
	// it was launched with instead of the template's current content.
	storedRecipe *store.Deployment

	reqs         map[string][]string
	profileNode  *store.Node
	targetVendor string
	selection    templateSelection
	// preflightSelection is the selection as the create's launch preflight
	// sees it: before the model binds the components and its API contract
	// (evaluateLaunchPreflight).
	preflightSelection templateSelection
	pool               map[string][]string
	poolErr            error
	placement          planning.Placement
	// placementErr is a placement refusal the preview keeps: when automatic
	// placement cannot pick nodes, the form still previews the template match,
	// node eligibility and form values instead of answering only a field error.
	placementErr   error
	eligibleLoaded bool
	fleet          []*store.Node // the nodes the eligibility was read from

	eng        deploy.Engine
	model      *store.Model
	servedName string
	base       *editLaunchBase
	launch     deploy.Materialized
	quick      deploy.LaunchConfig

	rankNodes     []*store.Node
	rankVariables []map[string]any
	// parallelInvalid: a parallelism the nodes cannot hold is reported on
	// its field, but the image and weight acquisition still resolves: they
	// depend only on the nodes and the model, and the form shows them above
	// the parallelism.
	parallelInvalid bool
	// poolFits: the node list found a node the draft fits.
	poolFits    bool
	weightFacts acquisition.WeightFacts
	node        *store.Node
	nodeFound   bool
	image       evaluateImageResult

	// The launch inputs a request owns, as the plan read them: the container
	// override layer it states and the mounts of the preview.
	requestOverrides deploy.ContainerOverrides
	modelMount       string
	componentMounts  []proto.MountSpec
}

// stopOnPlacementRefusal ends the preview after the node list when automatic
// placement was refused: the template match, the eligible nodes and the form
// values are answered, but there is no group to schedule or rank.
func (r *evaluateState) stopOnPlacementRefusal() bool {
	if r.placementErr == nil {
		return true
	}
	r.writeFieldErrors()
	return false
}

// loadEligible answers the node list once; the first call decides it. The
// eligibility answer rides along even when an early field error stops the
// preview: the node dropdown renders reasons for exactly those drafts.
// Requirements that cannot be read leave every node ineligible rather than
// every node eligible.
func (r *evaluateState) loadEligible(requests func(*store.Node) map[int]planning.TargetCardRequest) {
	if r.eligibleLoaded {
		return
	}
	// The floor of the image the draft runs, read once per evaluation; a
	// catalog that cannot be read judges no driver here, and the node's own
	// image check still refuses the platform's image below its floor.
	floor, _ := planning.LoadImageDriverFloor(r.s.d.Store, r.resp.Image)
	r.resp.EligibleNodes, r.resp.PoolPartitionCapability, r.fleet = r.s.evaluateEligibleNodes(r.selection, r.pool, r.poolErr, IsAutomaticPlacement(r.req) && r.req.NNodes <= 1, requests, floor)
	r.eligibleLoaded = true
}

// writeFieldErrors answers with the field errors collected so far.
func (r *evaluateState) writeFieldErrors() {
	r.loadEligible(nil)
	if r.placementErr != nil {
		// A refusal that could still preview carries its code beside the field
		// that fixes it, and echoes the degrees the deployer stated.
		field := "placement_mode"
		if containsProductCode(r.placementErr, messages.ErrorDistributedParallelIndivisible) {
			field = distributedErrorField(r.placementErr, r.placement)
		}
		r.errs.add(field, r.placementErr)
		keepEvaluationParallelism(r.resp.FormValues, r.placement)
	}
	// A draft with a field error still answers whether it can be checked,
	// so the switch does not flicker while the deployer fixes the field. A
	// refused placement has no node to check, so it is not asked.
	if r.resp.HealthCheckable == nil && r.placementErr == nil {
		r.s.noteHealthCheckable(r.ctx, &r.resp, r.req, r.selection)
	}
	r.out.fieldErrors(&r.resp, r.errs)
}

func addUtilizationBudgetDiagnostic(resp *dto.EvaluateResponse, params map[string]any, detail string) {
	if resp.Diagnostics == nil {
		resp.Diagnostics = &dto.DiagnosticReport{}
	}
	for _, check := range resp.Diagnostics.Checks {
		if check.ID == "gpu_memory_utilization" {
			return
		}
	}
	evidence := map[string]any{}
	maps.Copy(evidence, params)
	evidence["observer"] = "control_plane"
	resp.Diagnostics.Checks = append(resp.Diagnostics.Checks, dto.DiagnosticCheck{
		ID: "gpu_memory_utilization", Status: proto.CheckFail,
		Message: dto.ProductMessage{Code: messages.ErrorGPUUtilizationTooLow, Params: evidence, Message: detail},
	})
}

// finish runs the checks that need the previewed ranks and answers.
func (r *evaluateState) finish() bool {
	// Checked once the ranks are previewed, so the form shows the refusal
	// beside the launches and the draft that would satisfy it.
	r.errs.add(fieldContainerCmd, checkManualCommandRanks(r.req))
	// One replica's preview fits; the replicas past what the pinned cards
	// hold would never start (GWKS-572).
	r.errs.add("replicas", r.s.RequestPinnedReplicas(r.req))
	r.checkRequestedAPIPort()
	// The create resolves its launch on the per-node card count the request
	// states, where the plan above used the cards the scheduler assigned; a
	// memory-limited draft can get fewer cards than it states. The same
	// preflight here makes what the create would refuse a blocking error.
	if r.errs.empty() {
		if r.errs.add("", r.s.evaluateLaunchPreflight(r.ctx, r.eng, r.req, r.preflightSelection, r.targetVendor, r.profileNode, r.rankNodes, &r.resp, r.base, r.rankVariables, r.servedName)) {
			r.writeFieldErrors()
			return false
		}
	}
	// An automatic draft with no node is refused when no node of its pool
	// could ever run it. A node the list above found to fit settles that.
	if r.errs.empty() && r.req.NNodes <= 1 && r.placement.PD == nil && IsAutomaticPlacement(r.req) && r.resp.SelectedNode == nil && !r.poolFits {
		candidateReq := cloneRequest(*r.req)
		candidateReq.Image = r.resp.Image
		admissionSelection := r.selection
		admissionSelection.ExtraArgs = r.launch.TemplateResidual
		if _, err := r.s.checkPoolCanEverFit(r.ctx, &candidateReq, r.reqs, r.eng, r.model, admissionSelection, r.placement, r.quick, r.launch.UserResidual, r.servedName, r.modelMount, r.componentMounts, r.requestOverrides); err != nil {
			r.out.admissionErr = err
			var refusal *messages.ProductError
			if errors.As(err, &refusal) && refusal.Code() == messages.ErrorGPUUtilizationTooLow {
				addUtilizationBudgetDiagnostic(&r.resp, refusal.Params(), refusal.Error())
			}
			r.errs.add("", err)
		}
	}
	if !r.errs.empty() {
		r.out.fieldErrors(&r.resp, r.errs)
		return false
	}
	if r.s.edited != nil {
		err := r.checkPreviewedEdit()
		if KindOf(err) == KindInternal && err != nil {
			r.out.err = err
			return false
		}
		if r.errs.add("", err) {
			r.out.fieldErrors(&r.resp, r.errs)
			return false
		}
	}
	if r.s.review != nil && r.resp.OK {
		check, err := r.communityCheck()
		if err != nil {
			r.out.checkErr = err
			r.errs.add("", err)
			r.out.fieldErrors(&r.resp, r.errs)
			return false
		}
		r.resp.CommunityCheck = check
	}
	r.resp.Warnings = uniqueWarnings(r.resp.Warnings)
	r.out.answer(r.resp)
	return true
}

// keepEvaluationParallelism echoes the degrees the deployer entered into the
// form values, since a key missing from form_values clears the field.
func keepEvaluationParallelism(formValues map[string]any, placement planning.Placement) {
	if formValues == nil {
		return
	}
	if placement.TP > 0 {
		formValues["tp"] = placement.TP
	}
	if placement.PP > 0 {
		formValues["pp"] = placement.PP
	}
}

// distributedErrorField maps the distributed request errors onto the form
// fields that state them; placement is the degrees the request stated.
func distributedErrorField(err error, placement planning.Placement) string {
	var productErr *messages.ProductError
	if errors.As(err, &productErr) {
		switch productErr.Code() {
		case messages.ErrorMasterPortInvalid:
			return "master_port"
		case messages.ErrorDistributedTPRequired, messages.ErrorDistributedGPUCount:
			return "placement.tp"
		case messages.ErrorDistributedParallelismUnavailable:
			// Beside the degree left blank: filling it fixes the layout.
			if placement.TP > 0 {
				return "placement.pp"
			}
			return "placement.tp"
		case messages.ErrorDistributedTemplateTPMismatch, messages.ErrorDistributedTemplateLayout,
			messages.ErrorDistributedTemplateResolver, messages.ErrorDistributedTemplateRejected:
			return launchErrorField("placement.tp", productErr)
		case messages.ErrorDistributedParallelIndivisible:
			return "placement.pp"
		}
	}
	return "node_uuids"
}

// isParallelismField reports whether an evaluate error is about the
// parallelism rather than the node list; those leave acquisition resolvable.
func isParallelismField(field string) bool {
	return field == "placement.tp" || field == "placement.pp"
}

// evaluateParallelism is the split the draft launches with: the stated
// degrees, or the TP a single-node schedule settled on. Nil while neither
// is known.
func evaluateParallelism(placement planning.Placement, nnodes, scheduledTP int, scheduled bool, quick deploy.LaunchConfig, templateArgs, userArgs []string, engine string) (*dto.EvaluateParallelism, error) {
	spec := placement.Parallelism(nnodes)
	dp, err := deploy.PlacementDataParallel(engine, quick.DP, templateArgs, userArgs)
	if err != nil {
		return nil, err
	}
	spec.DP = dp
	if !spec.Stated() {
		if !scheduled {
			return nil, nil
		}
		spec.TP = scheduledTP
	}
	perNode, err := spec.GPUsPerNode()
	if err != nil {
		return nil, err
	}
	return &dto.EvaluateParallelism{TP: spec.TP, PP: spec.PP, Nodes: spec.NNodes, GPUsPerNode: perNode}, nil
}

// evaluationPlacement is the draft's placement as the evaluation plans it
// (requestPlacement), a malformed one read as empty.
func evaluationPlacement(req *dto.DeployRequest) planning.Placement {
	placement, _ := requestPlacement(req)
	return placement
}
