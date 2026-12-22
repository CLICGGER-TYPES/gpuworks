package deployment

import (
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// resolveEngineAndModel settles the engine, the image default and the model.
// A draft with a field error by now stops here.
func (r *evaluateState) resolveEngineAndModel() bool {
	var err error
	r.eng, err = deploy.SelectEngine(r.req.Engine)
	if err != nil {
		r.errs.add("engine", productError(messages.ErrorEngineInvalid, "unknown engine", map[string]any{"engine": r.req.Engine}))
		r.writeFieldErrors()
		return false
	}
	// Placement keeps the target-specific sleep refusals and their diagnostics.
	if sleepErr := planning.SleepDeclarable(r.req.Sleepable, r.eng.Name(), ""); sleepErr != nil {
		r.errs.add("sleepable", SleepDeclarationError(sleepErr))
	}
	if r.editing {
		r.errs.add("yield_policy", ValidateEditYieldPolicy(r.req.YieldPolicy, "yield_policy"))
	}
	// Whether the form may offer a yield policy other than never: the create's
	// own check, answered even when a field error stops the preview below.
	pd, pdErr := placementPD(r.req)
	if pdErr != nil {
		r.errs.add(fieldPDPlacement, pdErr)
	}
	yieldEligible := dto.EligibilityOf(planning.DraftYieldPolicyRefusal(r.req.Sleepable, r.eng.Name(), r.req.NNodes, pd != nil))
	r.resp.YieldPolicyEligible = &yieldEligible
	if !r.errs.empty() {
		// A draft with an early field error is what the form must fix before a
		// preview means anything; continuing would only re-report the same
		// rules from the assembled launch.
		r.writeFieldErrors()
		return false
	}
	profile, err := deploy.ProfileForTarget(r.eng.Name(), r.targetVendor)
	if err != nil {
		r.out.fail(err)
		return false
	}
	r.resp.Image = r.req.Image
	if r.resp.Image == "" {
		r.resp.Image = profile.DefaultImage
	}
	r.preflightSelection = r.selection
	r.preflightSelection.Components = append([]deploy.ComponentBinding(nil), r.selection.Components...)
	if r.placementErr != nil {
		// Resolving a template model can register artifacts. A refused
		// placement only needs the form and eligibility projections, so it
		// reads the model identity without persisting weights.
		r.model, err = r.s.featurePreviewModel(r.req.ModelID, r.selection)
		switch {
		case err == nil:
			return true
		case errors.Is(err, store.ErrNotFound):
			r.errs.add("model_id", err)
			r.writeFieldErrors()
		default:
			r.out.err = internal(err)
		}
		return false
	}
	if r.storedMultiEdit != nil {
		r.model, err = r.s.d.Store.GetModel(r.storedMultiEdit.ModelID)
	} else {
		r.model, err = r.s.resolveDeploymentModelFromTemplate(r.ctx, r.req.ModelID, &r.selection, r.req.TemplateID)
	}
	if r.errs.add("model_id", err) {
		r.writeFieldErrors()
		return false
	}
	r.s.noteHealthCheckableOf(&r.resp, &r.selection, r.model)
	// A quick registration may not have metadata yet. Keep evaluation and
	// scheduling usable, but tell clients that the VRAM estimate is incomplete.
	if r.model.WeightBytes <= 0 && (r.selection.Spec == nil || (r.selection.Spec.WeightBytes <= 0 && r.selection.Spec.RuntimeWeightBytes <= 0)) {
		r.resp.Skipped = true
		r.resp.SkipReason = "model weight size is unknown"
	}
	return true
}

// materializeLaunch decides the launch configuration and answers the form
// values read from it.
func (r *evaluateState) materializeLaunch() bool {
	r.servedName = strings.TrimSpace(r.req.ServedName)
	if strings.Contains(strings.ToLower(strings.TrimSpace(r.req.Image)), "@sha256:") {
		r.resp.Warnings = append(r.resp.Warnings, messages.NewWarning(messages.WarningImageDigestUnverified, map[string]any{"image": r.req.Image}))
	}
	var err error
	r.base, err = r.s.evaluationLaunchBase(r.excludeDeployment)
	if err != nil {
		r.out.err = internal(err)
		return false
	}
	// The preview of an edit runs with the limits the edit would keep.
	KeepStoredContainerResources(r.req, r.base.stored())
	// One materialization decides this deployment's launch configuration. The
	// preview below, the estimate, and a create submitted from this form all
	// read the same object.
	r.launch, err = materializeDeployRequestWithBase(r.eng.Name(), r.req, r.selection, requestTargetCards(r.profileNode, r.req), r.s.requestEngineVersion(r.eng.Name(), r.req, r.selection, r.targetVendor, r.profileNode), r.base)
	if r.errs.add(fieldExtraArgs, err) {
		// Best-effort composite ownership for the form even when materialization
		// rejected a conflict, so create and edit views keep showing which flag
		// governs the conflicting controls instead of reverting to blank or stale state.
		submittedExtra, _ := deploy.ParseArgsText(r.req.ExtraArgs)
		r.resp.CompositeFlagParams, _ = deploy.CompositeFlagParams(r.eng.Name(), r.selection.ExtraArgs, submittedExtra)
		// ProductErrors that name a key land on that key's control; the
		// extra-args parse error is the one that starts on the text box.
		r.writeFieldErrors()
		return false
	}
	r.quick = r.launch.Quick
	// Materialization parsed this text already. Compare the original user
	// tokens before any flags moved into fields or were derived for a task.
	submittedExtra, _ := deploy.ParseArgsText(r.req.ExtraArgs)
	var storedArgs *deploy.StoredLaunchConfig
	if r.base != nil {
		storedArgs = &r.base.Args
	}
	if command, err := effectiveRequestCommand(r.req, r.selection); err == nil && command.InterpretEngineDialect && !sameStoredExtraArgs(r.eng.Name(), submittedExtra, storedArgs) {
		r.resp.Warnings = append(r.resp.Warnings, deploy.ExtraArgsEngineWarnings(r.eng.Name(), r.launch.UserResidual)...)
	}
	pd, pdErr := placementPD(r.req)
	if pdErr != nil {
		r.errs.add(fieldPDPlacement, pdErr)
		r.writeFieldErrors()
		return false
	}
	priority := requestPriorityScheduling(r.req, r.eng.Name(), r.targetVendor, pd != nil, r.launch.TemplateResidual, r.launch.UserResidual, r.selection.Entrypoint)
	r.resp.PriorityScheduling = &priority
	if _, priorityErr := ResolvePriorityScheduling(r.req.PriorityScheduling, priority); r.errs.add("priority_scheduling", priorityErr) {
		r.writeFieldErrors()
		return false
	}
	r.resp.EffectiveParams = launchConfigMap(r.quick)
	// A raw model's launch includes task defaults for the current image.
	// The create form resubmits this field across image changes, so echo
	// only the submitted arguments left after lifting dictionary flags.
	formArgs := r.launch.UserResidual
	if !r.editing && r.selection.Spec == nil && len(formArgs) > 0 {
		_, formArgs, err = deploy.ReverseArgs(r.eng.Name(), submittedExtra)
		if r.errs.add(fieldExtraArgs, err) {
			r.writeFieldErrors()
			return false
		}
	}
	formValues := launchConfigMap(r.quick)
	formValues["extra_args"] = deploy.FormatArgsText(formArgs)
	r.resp.FormValues = formValues
	r.resp.Defaults = &dto.EvaluateDefaults{ModelMount: deploy.DefaultModelMount, MasterPort: deploy.DefaultMasterPort, Engine: deploy.DefaultEngine}
	r.resp.EngineDecidesParamKeys = r.launch.EngineDecidesParamKeys
	r.resp.CompositeFlagParams = r.launch.CompositeFlagParams
	r.resp.Moved = r.launch.Moved
	r.resp.TemplateParams = r.launch.TemplateParams
	r.resp.TemplateResidualArgs = r.launch.TemplateResidual
	// The form values are already answered, so the deployer sees the share
	// the refusal is about and can lower it. An edit preview is asked as the
	// edit is (CheckEditSleepHostBacking): a deployment that already sleeps
	// is not asked again while it stays on its nodes at a share that does
	// not grow.
	if r.errs.add("sleepable", r.s.CheckEditSleepHostBacking(r.eng.Name(), r.req, r.quick, r.base.stored(), r.profileNode)) {
		r.writeFieldErrors()
		return false
	}
	// The create's rule on the pinned cards, on the degree field it names;
	// an edit preview judges it as the edit does (CheckEditPinnedParallelism).
	// When the launch's data-parallel degree cannot be read, the rule is
	// skipped here: the distributed and plan steps report that degree on
	// data_parallel_size.
	if fitErr, _ := checkEditPinnedParallelism(r.eng.Name(), r.req, r.launch, r.base.stored()); r.errs.add("placement.tp", fitErr) {
		r.writeFieldErrors()
		return false
	}
	// Settle the served-name marker for rank evaluation after copying form and
	// effective params, so the internal empty-string marker never leaks to the UI.
	if r.req.NNodes > 1 && templatePlacementResolver(r.selection.Placement) != "" {
		r.servedName = distributedServedName(r.req, r.model, &r.quick)
	}
	return true
}
