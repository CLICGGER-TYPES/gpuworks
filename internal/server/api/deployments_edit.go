package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// editDeployment answers PUT /deployments/{id}: the deploy form's draft
// (GET /deployments/{id}/draft) sent back with an edit. What the deployment
// is cannot change (dto.DeploymentDraft.Locked); everything else is judged
// by the rules a create is judged by and written in one change with the way
// it reaches the instances. ?dry_run=1 answers the plan and writes nothing.
func (a *apiHandlers) editDeployment(w http.ResponseWriter, r *http.Request) {
	tenant := a.inTenant(r)
	dep, err := tenant.Deployment(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var body dto.DeploymentEditRequest
	if !decodeJSONBody(w, r, &body) {
		return
	}
	if dep.State == store.DeployDeleting {
		writeProductError(w, http.StatusConflict, ErrorDeploymentDeleting, "the deployment is being deleted", nil)
		return
	}
	reqs, err := tenant.DeploymentRequirements(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	draft, err := a.deploymentDraft(dep, reqs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if strings.TrimSpace(body.BaseRevision) == "" {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "base_revision is required: send back the revision of the draft the edit was made on", map[string]any{"field": "base_revision", "detail": "required"})
		return
	}
	if body.BaseRevision != draft.Revision {
		writeProductError(w, http.StatusConflict, ErrorDeploymentChanged, "the deployment changed since its draft was read; read the draft again", map[string]any{"revision": draft.Revision})
		return
	}
	if field := lockedChange(draft, &body.Deployment); field != "" {
		writeProductError(w, http.StatusBadRequest, ErrorDeploymentFieldNotEditable, "the field cannot change on an existing deployment; clone it to change "+field, map[string]any{"field": field})
		return
	}
	shape, err := deploymentShape(dep)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	deployment.PreservePlanPin(dep, reqs, &body.Deployment)
	next, nextReqs, status, err := a.editedDeployment(r.Context(), dep, reqs, shape, &body.Deployment)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	if err := a.deployments().CheckManagedEdit(r.Context(), a.deploymentCaller(r), dep, next); err != nil {
		writeUseCaseErr(w, err)
		return
	}
	changes := deploymentChanges(a.d.Store, dep, reqs, next, nextReqs)
	if !a.readsLaunchSecrets(r) {
		// A read token reaches the dry run, and a refused base_revision
		// tells it the current one: the plan shows it no stored secret.
		maskChanges(changes, deploymentEnvHider(dep, next))
	}
	plan, err := a.deploymentEditPlan(tenant, dep, next, changes, draft.Revision)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Changing a deployment under a standing L2 sleep order to an image that
	// cannot reload weights after L2 fails in EditDeployment unless the edit
	// wakes it. Refuse it before dry_run=1 whenever no wake choice can save it
	// (!plan.CanWake) or the caller explicitly previewed a non-waking apply
	// (body.Apply != "" && !body.Wake); an unspecified UI preview with
	// plan.CanWake still receives the plan so the operator can pick wake.
	if (!plan.CanWake || body.Apply != "") && !body.Wake {
		if refusal := planning.CheckEditStandingL2Image(dep, next); refusal != nil {
			writeSleepRefusal(w, http.StatusConflict, refusal)
			return
		}
	}
	if dryRun := r.URL.Query().Get("dry_run"); dryRun == "1" || dryRun == "true" {
		writeJSON(w, http.StatusOK, plan)
		return
	}
	// How the edit asks to reach the instances is judged whether or not it
	// changes anything: an apply, wake or start the plan does not offer is
	// refused, not answered as a no-op (GWKS-593).
	edit, refusal := deployment.EditApply(plan, body)
	if refusal != nil {
		writeErr(w, http.StatusBadRequest, refusal)
		return
	}
	// While the server refuses growth (ADR 0131 decision 3) an edit that
	// places anything new is refused; one that only writes configuration
	// is served. The write below happens only while the deployment is
	// still the one read here (EditDeployment).
	if growth := platformGrowthRefusal(r.Context()); growth != nil && planning.EditGrows(dep, next, edit.Apply, edit.Start) {
		writeErr(w, http.StatusForbidden, growth)
		return
	}
	// A start launches the edited configuration on a stopped deployment: it
	// is judged as POST /start judges it.
	if edit.Start {
		if err := a.deployments().CheckStartSleepHostBacking(next); err != nil {
			writeUseCaseErr(w, err)
			return
		}
	}
	// The replicas the edit launches (a start, or more of them on a running
	// deployment) are judged against the tenant's count limits as a start
	// or a scale is (ADR 0102 decision 3.1).
	if err := a.deployments().CheckEditCounts(dep, next, nextReqs, edit.Start); err != nil {
		writeUseCaseErr(w, err)
		return
	}
	// Nothing changed and nothing to start or replace: there is nothing to
	// write. With instances on an earlier configuration, an apply of rolling
	// or all with no change replaces them (ADR 0128).
	if len(changes) == 0 && !edit.Start && edit.Apply == store.EditApplyNone {
		writeJSON(w, http.StatusOK, dto.DeploymentEditResult{Plan: plan, Deployment: a.deploymentAnswer(r, dep)})
		return
	}
	if edit.Apply != store.EditApplyNone {
		if err := deployment.CheckRestartStorage(tenant, a.d.Store, dep); err != nil {
			writeUseCaseErr(w, err)
			return
		}
	}
	// Nothing changed and instances on an earlier configuration are replaced:
	// that is a restart, recorded as the restart endpoint records it (ADR
	// 0128). A rolling one records the replicas it replaces, counted before
	// the write as the endpoint counts them.
	restartOnly := len(changes) == 0 && edit.Apply != store.EditApplyNone
	rollingReplicas := 0
	if restartOnly && edit.Apply == store.EditApplyRolling {
		var err error
		if rollingReplicas, err = deployment.RollingRestartReplicas(tenant, a.deploymentUnitMatch, dep); err != nil {
			writeUseCaseErr(w, err)
			return
		}
	}
	edit.Next = next
	if edit.Wake {
		// The wake is an operator's order like POST /wake: a sleep's guard
		// counts how long it has to land from this entry.
		edit.WakeRecord = deployment.WakeOrdered(a.operatorName(r))
	}
	if !sameRequirementSets(reqs, nextReqs) {
		edit.Requirements = nextReqs
	}
	retired, err := a.d.Store.EditDeployment(dep, reqs, edit)
	if err != nil {
		var refusal *messages.ProductError
		switch {
		case writeTenantDisabled(w, err):
		case errors.As(err, &refusal) && refusal.Code() == messages.ErrorSleepL2ImageUnsupported:
			writeErr(w, http.StatusConflict, refusal)
		case errors.Is(err, store.ErrStateChanged):
			writeProductError(w, http.StatusConflict, ErrorDeploymentChanged, "the deployment changed while the edit was written; read the draft again", nil)
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, http.StatusNotFound, err)
		default:
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	switch {
	case restartOnly && edit.Apply == store.EditApplyAll:
		a.operatorEvent(r, dep, store.EventDeploymentRestarted, map[string]any{"instances": retired})
	case restartOnly:
		a.operatorEvent(r, dep, store.EventDeploymentRollingRestarted, map[string]any{"replicas": rollingReplicas})
	}
	if len(changes) > 0 {
		// A start with nothing changed is no edit to record.
		fields := make([]string, 0, len(changes))
		for _, change := range changes {
			fields = append(fields, change.Field)
		}
		a.d.Store.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindSchedule, store.EventDeploymentEdited, map[string]any{
			"fields": strings.Join(fields, ", "), "count": len(fields), "apply": string(edit.Apply),
		})
	}
	updated, err := tenant.Deployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if updatedReqs, err := tenant.DeploymentRequirements(dep.ID); err == nil {
		if fresh, err := a.deploymentDraft(updated, updatedReqs); err == nil {
			plan.Revision = fresh.Revision
		}
	}
	writeJSON(w, http.StatusOK, dto.DeploymentEditResult{Plan: plan, Deployment: a.deploymentAnswer(r, updated)})
}

// lockedChange names the first locked field the request changes, empty when
// it changes none. A locked field the request leaves unstated (empty, zero)
// keeps the deployment's value, so a client may send only what it edits of
// them; a stated one must match the draft.
func lockedChange(draft dto.DeploymentDraft, req *dto.DeployRequest) string {
	was := draft.Deployment
	differs := map[string]bool{
		"model_id":             req.ModelID != 0 && req.ModelID != was.ModelID,
		"template_id":          req.TemplateID != 0 && req.TemplateID != was.TemplateID,
		"template_spec_source": req.TemplateSpecSource != "" && req.TemplateSpecSource != was.TemplateSpecSource,
		"template_spec_name":   req.TemplateSpecName != "" && req.TemplateSpecName != was.TemplateSpecName,
		"scenario":             req.Scenario != "" && req.Scenario != was.Scenario,
		"engine":               req.Engine != "" && engineName(req.Engine) != engineName(was.Engine),
		"target_vendor":        req.TargetVendor != "" && accelerator.NormalizeVendor(req.TargetVendor) != was.TargetVendor,
		"served_name":          strings.TrimSpace(req.ServedName) != "" && strings.TrimSpace(req.ServedName) != was.ServedName,
		"model_source":         modelSourceChanged(req.ModelSource, was.ModelSource),
		"nnodes":               req.NNodes != 0 && req.NNodes != was.NNodes,
		"node_uuid":            req.NodeUUID != "" && req.NodeUUID != was.NodeUUID,
		"node_uuids":           len(req.NodeUUIDs) > 0 && !slices.Equal(req.NodeUUIDs, was.NodeUUIDs),
		"node_requirements":    req.NodeRequirements != nil && !sameRequirementSets(req.NodeRequirements, was.NodeRequirements),
		"placement_mode":       req.PlacementMode != "" && req.PlacementMode != was.PlacementMode,
		"placement_strategy":   req.PlacementStrategy != "" && req.PlacementStrategy != was.PlacementStrategy,
		"master_addr":          req.MasterAddr != "" && req.MasterAddr != was.MasterAddr,
		"master_port":          req.MasterPort != 0 && req.MasterPort != was.MasterPort,
		"dist_group":           req.DistGroup != "" && req.DistGroup != was.DistGroup,
		"dist_role":            req.DistRole != "" && req.DistRole != was.DistRole,
		"node_rank":            req.NodeRank != 0 && req.NodeRank != was.NodeRank,
		"replicas":             req.Replicas != 0 && req.Replicas != was.Replicas,
		"vram_limit_gib":       req.VRAMLimitGiB != 0 && gibBytes(req.VRAMLimitGiB) != gibBytes(was.VRAMLimitGiB),
		"partition_backend":    req.PartitionBackend != "" && req.PartitionBackend != was.PartitionBackend,
		"placement":            req.Placement != nil && !deployment.SameLockedPlacement(was.Placement, req.Placement),
		"placement.units":      deployment.UnitsChanged(was.Placement, req.Placement),
	}
	for _, field := range draft.Locked {
		if differs[field] {
			return field
		}
	}
	return ""
}

func engineName(name string) string {
	if engine, err := deploy.SelectEngine(name); err == nil {
		return engine.Name()
	}
	return name
}

func modelSourceChanged(req, was *dto.ModelSource) bool {
	if req == nil {
		return false
	}
	var storage uint
	var provider string
	if was != nil {
		storage, provider = was.StorageID, was.Provider
	}
	return req.StorageID != storage || (req.Provider != "" && req.Provider != provider)
}

// editedDeployment is the deployment as the edit leaves it, and the node
// requirements it then has, judged by the rules a create is judged by. The
// launch configuration starts from the stored one (deploy.MaterializeInput.
// Base) and the template layer from the deployment's own snapshot, so what
// the edit does not touch stays exactly as the deployment runs it.
func (a *apiHandlers) editedDeployment(ctx context.Context, dep *store.Deployment, reqs map[string][]string, shape string, req *dto.DeployRequest) (*store.Deployment, map[string][]string, int, error) {
	bad := func(err error) (*store.Deployment, map[string][]string, int, error) {
		return nil, nil, http.StatusBadRequest, err
	}
	internal := func(err error) (*store.Deployment, map[string][]string, int, error) {
		return nil, nil, http.StatusInternalServerError, err
	}
	if err := deployment.ValidateEditYieldPolicy(req.YieldPolicy, "deployment.yield_policy"); err != nil {
		return bad(err)
	}
	name, err := deployment.EditedName(dep.Name, req.Name)
	if err != nil {
		return bad(err)
	}
	next := *dep
	next.Name = name
	// The deployment's shape and vendor are not the edit's: an unstated
	// field reads as the deployment's own.
	req.NNodes, req.TargetVendor = max(dep.NNodes, 1), planning.RequirementVendor(reqs)
	// A new image under automatic placement is its vendor's (ADR 0019,
	// 2026-12-04 amendment): another vendor's is refused, and a deployment
	// that stored no vendor takes the image's.
	settledReqs, err := a.deployments().SettleEditedImageVendor(req, dep, reqs)
	if err != nil {
		return nil, nil, useCaseStatus(err), err
	}
	if shape != deploymentShapeSingle {
		req.Replicas = max(dep.Replicas, 1)
	}
	if err := deployment.ValidateEditedReplicaShape(req, dep); err != nil {
		return bad(err)
	}
	if err := deployment.ValidateStartTimeout(req); err != nil {
		return bad(err)
	}
	deployment.KeepStoredContainerResources(req, dep)
	if err := deployment.ValidateContainerResources(req); err != nil {
		return bad(err)
	}
	if err := deployment.ValidateHealthCheckThreshold(req); err != nil {
		return bad(err)
	}
	if err := deployment.ValidateRequestContainerOverrides(req.ContainerOverrides, "deployment."); err != nil {
		return bad(err)
	}
	if err := a.deployments().ValidateMountModels(req); err != nil {
		return bad(err)
	}
	model, err := a.d.Store.GetModel(dep.ModelID)
	if err != nil {
		return internal(err)
	}
	engine, err := deploy.SelectEngine(dep.Engine)
	if err != nil {
		return internal(err)
	}
	// A single-node deployment's requirements are read from the request
	// below; a multi-node or PD one keeps its own, with the vendor a new
	// image settled.
	nextReqs := settledReqs
	if shape == deploymentShapeSingle {
		if deployment.IsAutomaticPlacement(req) {
			// The node an automatic draft's evaluation picked is the form's
			// preview; where the replicas run is the requirements' to say.
			req.NodeUUID = ""
		}
		var strategy store.PlacementStrategy
		nextReqs, strategy, err = a.deployments().RequestPlacement(req)
		if err != nil {
			return nil, nil, useCaseStatus(err), err
		}
		next.PlacementStrategy = strategy
	}
	var node *store.Node
	if pinned, ok := planning.PinnedNode(nextReqs); ok && shape == deploymentShapeSingle {
		node, err = a.deployments().RequestNode(pinned)
		if err != nil {
			var refused *messages.ProductError
			if errors.As(err, &refused) {
				return bad(err)
			}
			return internal(err)
		}
		next.NodeID = node.ID
	} else if id := deployment.PriorityNodeID(dep); id != 0 {
		node, err = a.d.Store.NodeByID(id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return internal(err)
		}
	}
	if shape == deploymentShapeSingle {
		next.Replicas = req.Replicas
		next.VRAMLimitBytes = gibBytes(req.VRAMLimitGiB)
		next.PartitionBackend = ""
		if node != nil {
			if next.PartitionBackend, err = deployment.ResolvePartitionBackend(node, req.VRAMLimitGiB, req.PartitionBackend); err != nil {
				return bad(err)
			}
		} else if req.VRAMLimitGiB > 0 {
			next.PartitionBackend = strings.TrimSpace(req.PartitionBackend)
		}
		placement := deployment.StoredPlacement(req.Placement, deployment.IsAutomaticPlacement(req))
		if _, err := planning.ParsePlacement(placement); err != nil {
			return bad(err)
		}
		next.Placement = deployment.KeepStoredPlacement(dep.Placement, placement)
		// Only a card choice the edit makes is judged: an edit of other
		// fields still saves after a pinned card stops being reported.
		if next.NodeID != dep.NodeID || next.Placement != dep.Placement {
			if err := deployment.RequestCardsOnNode(req, node); err != nil {
				return bad(err)
			}
		}
		// The replicas, the pinned cards and their parallelism are edited
		// together: the result is judged as a create is (GWKS-572).
		if err := a.deployments().CheckEditedPinnedReplicas(dep, &next, nextReqs); err != nil {
			return nil, nil, useCaseStatus(err), err
		}
	}

	base, err := storedLaunchConfig(dep)
	if err != nil {
		return internal(err)
	}
	extra, err := deploy.ParseArgsText(req.ExtraArgs)
	if err != nil {
		return bad(wrapProductError(ErrorExtraArgsInvalid, "extra_args cannot be parsed", deploy.ArgvTextParams(err), err))
	}
	if err := deploy.ValidateExtraArgsJSON(extra); err != nil {
		return bad(err)
	}
	snapshot, err := planning.DeploymentTemplate(dep)
	if err != nil {
		return internal(err)
	}
	overrides, err := deployment.RequestContainerOverrides(req.ContainerOverrides)
	if err != nil {
		return bad(deployment.DockerArgErrorFor(dep.TenantID, err))
	}
	// An edit may keep the host access the deployment states; what it adds
	// is judged by the security setting (ADR 0129 decision 6). Outside the
	// default tenant nothing is kept (decision 9).
	if err := a.deployments().CheckContainerHostAccess(dep.TenantID, overrides, dep); err != nil {
		return nil, nil, useCaseStatus(err), err
	}
	command, err := deploy.ResolveEffectiveCommand(overrides, snapshot.Entrypoint)
	if err != nil {
		return bad(err)
	}
	if err := deployment.ValidateChangedExtraArgs(engine.Name(), extra, command, &deploy.StoredLaunchConfig{Engine: dep.Engine, ExtraArgsText: dep.ExtraArgs}); err != nil {
		return bad(err)
	}
	launch, err := deploy.Materialize(deploy.MaterializeInput{
		Engine: engine.Name(), Command: &command, Raw: req.QuickParams, Unset: req.QuickParamsUnset, NoInherit: req.QuickParamsNoInherit,
		TemplateArgs: snapshot.ExtraArgs, ExtraArgs: extra, Cards: deployment.DeployTargetCards(node, req.Placement), Base: &base,
		FieldRoot: "deployment.",
	})
	if err != nil {
		return bad(err)
	}
	if err := deployment.ValidateEditedLaunchConfig(engine.Name(), req, extra, base, launch.Quick); err != nil {
		return bad(err)
	}
	if err := a.deployments().CheckRequestedAPIPort(req, snapshot.ExtraArgs, dep.ID); err != nil {
		return bad(err)
	}
	// The create's rule on the pinned cards, judged as the edit preview
	// judges it: only when the edit changes what the rule reads.
	if err := deployment.CheckEditPinnedParallelism(engine.Name(), req, launch, dep); err != nil {
		return bad(err)
	}
	if shape == deploymentShapeMulti {
		if err := a.deployments().PreflightDistributedEdit(ctx, dep, req, engine, launch, snapshot, model); err != nil {
			return bad(err)
		}
		withUnits, err := deployment.WithStoredUnits(dep.Placement, deployment.StoredPlacement(req.Placement, false))
		if err != nil {
			return internal(err)
		}
		next.Placement = deployment.KeepStoredPlacement(dep.Placement, withUnits)
	}
	if shape == deploymentShapePD {
		if err := planning.CheckPDArgs(engine.Name(), launch.TemplateResidual, launch.UserResidual); err != nil {
			return bad(err)
		}
	}
	quickParams, err := deploy.KeepLegacyQuickParams(dep.QuickParams, deployment.LaunchConfigJSON(launch.Quick), req.QuickParamsUnset)
	if err != nil {
		return internal(err)
	}
	next.QuickParams = keepEquivalentJSON(dep.QuickParams, quickParams)
	next.ExtraArgs = deploy.FormatArgsText(launch.UserResidual)
	storedOverrides, err := storedObject(dep.ContainerOverrides)
	if err != nil {
		return internal(err)
	}
	if !sameJSON(deployment.DraftContainerOverrides(storedOverrides), deployment.DraftContainerOverrides(req.ContainerOverrides)) {
		next.ContainerOverrides = jsonStr(req.ContainerOverrides)
	}
	if image := strings.TrimSpace(req.Image); image != "" {
		// The snapshot keeps the template's image: its pull sources apply
		// only while the deployment runs that image (ImageSourcesFor).
		next.Image = image
	}
	// A changed image or node is judged on the nodes it names as a create
	// judges it: the platform's CUDA image below a node's driver floor, or
	// an image the node's platform cannot run, is refused (ADR 0019).
	if next.Image != dep.Image || next.NodeID != dep.NodeID || !sameRequirementSets(reqs, nextReqs) {
		if err := a.deployments().AdmitEditedImage(engine.Name(), next.Image, req, dep); err != nil {
			if deployment.KindOf(err) == deployment.KindInvalid {
				return bad(err)
			}
			return internal(err)
		}
	}
	if sleepErr := planning.SleepDeclarable(req.Sleepable, engine.Name(), req.TargetVendor); sleepErr != nil {
		return bad(sleepErr)
	}
	next.Sleepable = req.Sleepable
	// Sleep is judged on the host memory behind it, as a create is: refused,
	// not saved and restarted into an engine the kernel kills.
	if err := a.deployments().CheckEditSleepHostBacking(engine.Name(), req, launch.Quick, dep, node); err != nil {
		return nil, nil, useCaseStatus(err), err
	}
	// A yield policy that gives way needs the sleep it gives way by, as on
	// create (planning.YieldPolicyRefusal); the policy is changed on its own
	// route, so the edit is refused rather than the policy dropped.
	if next.Policy().Yield != yieldpolicy.Never && planning.YieldPolicyRefusal(&next) == ErrorSleepNotEnabled {
		return bad(productError(messages.ErrorYieldPolicyNeedsSleep,
			fmt.Sprintf("the deployment gives its cards way by yield policy %s; set the policy to never before turning sleep off", next.YieldPolicy),
			map[string]any{"policy": next.YieldPolicy}))
	}
	if next.HealthCheck, next.HealthCheckThresholdSec, err = deployment.CreateHealthCheck(req, model); err != nil {
		return bad(err)
	}
	next.TokenizeDisabled = req.TokenizeEnabled != nil && !*req.TokenizeEnabled
	// An edit that says nothing keeps the deployment's switch, as far as the
	// edited launch still allows it; turning it on is asked for explicitly.
	// What is stored is the switch the launch runs with, the value the
	// draft states (deployment.TurnOffUnrunPriorityScheduling).
	priorityVendor := planning.RequirementVendor(planning.WithNodeVendor(nextReqs, node))
	priority := deployment.PrioritySchedulingForCommand(engine.Name(), priorityVendor, shape == deploymentShapePD, launch.TemplateResidual, launch.UserResidual, overrides, snapshot.Entrypoint)
	requested := req.PriorityScheduling
	if requested == nil {
		kept := dep.PriorityScheduling && priority.OK
		requested = &kept
	}
	if next.PriorityScheduling, err = deployment.ResolvePriorityScheduling(requested, priority); err != nil {
		return bad(err)
	}
	next.StartTimeoutSec = req.StartTimeoutSec
	resources := deployment.RequestResourceLayer(req)
	next.CPULimitMillis, next.MemoryLimitBytes = resources.CPUMillis, resources.MemoryBytes
	next.RoutingPolicy = req.RoutingPolicy
	launchChanged := next.QuickParams != dep.QuickParams || next.ExtraArgs != dep.ExtraArgs ||
		next.ContainerOverrides != dep.ContainerOverrides || next.Image != dep.Image ||
		next.CPULimitMillis != dep.CPULimitMillis || next.MemoryLimitBytes != dep.MemoryLimitBytes
	next.TemplateDeviated = dep.TemplateDeviated || launchChanged
	// A single-node deployment no node could ever run is refused, as on
	// create; a multi-node or PD one names its nodes and is judged there.
	if shape == deploymentShapeSingle && (launchChanged || !sameRequirementSets(reqs, nextReqs) || next.Placement != dep.Placement ||
		next.VRAMLimitBytes != dep.VRAMLimitBytes || next.PartitionBackend != dep.PartitionBackend || next.Sleepable != dep.Sleepable) {
		if err := a.deployments().CheckStoredCanEverFit(ctx, &next, nextReqs); err != nil {
			// A launch the edited configuration cannot resolve is the edit's
			// to correct, as it is the request's on create.
			var refused *messages.ProductError
			var unresolved *planning.LaunchResolveError
			if errors.As(err, &refused) || errors.As(err, &unresolved) {
				return bad(err)
			}
			return internal(err)
		}
	}
	return &next, nextReqs, 0, nil
}

func nodeUUIDOf(st *store.Store, id uint) string {
	if node, err := st.NodeByID(id); err == nil {
		return node.UUID
	}
	return ""
}
