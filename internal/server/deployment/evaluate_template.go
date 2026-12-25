package deployment

import (
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// resolveTemplate reads the request, applies the template selection and
// starts the response every later exit carries.
func (r *evaluateState) resolveTemplate() bool {
	// An automatic request runs the vendor of the image it names; an edit
	// is judged so only when it changes the image (SettleEditedImageVendor).
	switch err := r.settleImageVendor(); {
	case err == nil:
	case KindOf(err) == KindInternal:
		r.out.err = err
		return false
	default:
		r.errs.add("node_requirements", err)
	}
	edited, err := r.s.editedDeployment(r.excludeDeployment, r.req)
	if err != nil {
		r.out.err = internal(err)
		return false
	}
	if edited != nil && edited.NNodes > 1 {
		storedPD, pdErr := planning.PDOf(edited.Placement)
		if pdErr != nil {
			r.out.err = internal(pdErr)
			return false
		}
		if storedPD == nil {
			r.storedMultiEdit = edited
		}
	}
	// PUT edits the stored recipe even when a catalog import changed or removed
	// it, and so does the preview of a multi-node edit. For a managed
	// deployment the template's current content may also be the owner's own
	// newer edit of a private copy, which the deployment does not run.
	r.storedRecipe = r.storedMultiEdit
	if r.storedRecipe == nil {
		r.storedRecipe = r.s.edited
	}
	// An automatic multi-node or PD request is previewed on the nodes the
	// server would pick now; the create picks again. An ordinary multi-node
	// edit already names the ranks to validate, including deployments with
	// auto scaling. A placement refusal the form can fix keeps the preview:
	// the template match, the node list and the form values still render,
	// and the refusal rides beside its field.
	var autoPlaced bool
	if r.storedMultiEdit == nil {
		var autoErr error
		autoPlaced, autoErr = r.s.autoPlaceRequest(r.req)
		if autoErr != nil {
			var classified *kindError
			if errors.As(autoErr, &classified) {
				r.out.err = autoErr
				return false
			}
			if !keepsEvaluationOnPlacementRefusal(r.req, autoErr) {
				r.errs.add("placement_mode", autoErr)
				r.out.fieldErrors(&dto.EvaluateResponse{SchemaVersion: evaluateSchemaVersion, Replicas: r.req.Replicas, AutoPlaced: true}, r.errs)
				return false
			}
			r.placementErr = autoErr
		}
	}
	r.reqs = r.s.collectEvaluationRequestErrors(r.req, edited, r.errs)
	r.profileNode, _ = r.s.d.Store.NodeWithGPUs(templateTargetNodeUUID(r.req.NodeUUID, r.req.NodeUUIDs))
	r.targetVendor = accelerator.NormalizeVendor(r.statedVendor)
	if strings.TrimSpace(r.statedVendor) != "" && r.targetVendor == "" {
		r.errs.add("target_vendor", productError(messages.ErrorTargetVendorInvalid, "target_vendor is not supported", map[string]any{"vendor": r.statedVendor}))
	}
	if r.targetVendor == "" {
		// As on create: a named node's vendor is the target's.
		r.targetVendor = planning.RequirementVendor(planning.WithNodeVendor(r.reqs, r.profileNode))
	}
	hardware := nodeTemplateHardware(r.profileNode)
	// An explicitly named spec is a complete execution contract and resolves
	// without hardware facts; injecting the vendor hint here would turn the
	// cc-less GPU into a chipmatch rejection and make automatic placement with
	// a selected template impossible. The vendor hint serves the unnamed-spec
	// matching path only.
	if hardware.GPU.Vendor == "" && r.req.TemplateSpecName == "" {
		hardware.GPU.Vendor = r.targetVendor
	}
	if r.storedRecipe != nil {
		snapshot, err := planning.DeploymentTemplate(r.storedRecipe)
		if err != nil {
			r.out.err = internal(err)
			return false
		}
		r.selection = restoreTemplateSelection(snapshot)
		if r.req.Engine == "" {
			r.req.Engine = r.storedRecipe.Engine
		}
		if strings.TrimSpace(r.req.ServedName) == "" {
			r.req.ServedName = r.storedRecipe.ServedName
		}
	} else {
		// A placement the server refused still previews the template: an unnamed
		// spec keeps its candidate predicates, a named one resolves without a pin.
		r.selection, err = r.s.evaluateTemplateSelection(r.req, hardware, r.placementErr != nil)
		if err != nil {
			r.out.err = invalidUnlessClassified(err)
			return false
		}
	}
	if r.req.VRAMLimitGiB > 0 && r.req.Image != "" {
		image := planning.ImageCapabilitiesOf(r.s.d.Store, r.req.Image)
		r.errs.add("", deploy.ValidateImageDGPUMemoryQuota(r.req.Image, image, requestVRAMLimitBytes(r.req)))
	}
	r.errs.add(fieldPDPlacement, checkPDSpec(r.selection, r.req.Placement))
	trimServedName(r.req)
	// The mounts the request states are judged against the assembled launch's
	// own rules here, so the form learns about a duplicate or nested target at
	// the same moment it learns everything else about the draft.
	if err := validateMountRowRequest(r.req, mountRowTargets(r.selection.Components, requestModelMount(r.req))); err != nil {
		r.errs.add(FieldContainerMounts, err)
	} else if err := r.s.ValidateMountModels(r.req); err != nil {
		r.errs.add(FieldContainerMounts, err)
	}
	// Report every environment conflict and refused Docker arg in one preview.
	ownOverrides, _ := decodeRequestContainerOverrides(r.req.ContainerOverrides)
	for _, err := range containerEnvErrors(ownOverrides) {
		r.errs.add(FieldContainerEnv, err)
	}
	for _, err := range deploy.DockerArgErrors(ownOverrides.DockerArgs, ownOverrides.ShmBytes) {
		r.errs.add(FieldContainerDocker, err)
	}
	hostAccessWarnings, ok := r.judgeContainerHostAccess(ownOverrides)
	if !ok {
		return false
	}
	// Each replica is placed as its own unit; this tree admits no joint
	// multi-replica group, so the scope is always per-replica. The response
	// exists from here on so every field-error exit carries the template facts
	// it already resolved.
	r.resp = dto.EvaluateResponse{SchemaVersion: evaluateSchemaVersion, OK: true, Replicas: r.req.Replicas, AutoPlaced: autoPlaced || r.placementErr != nil, PlanScope: "per_replica", TemplateMatch: r.selection.Match, MatchedBy: r.selection.MatchedBy, TemplateDeviated: r.selection.Deviated}
	if r.selection.ManualCommandDefault {
		// The spec owns its command: the editor starts from that script.
		r.resp.ManualCommandDraft = r.selection.Spec.ManualCommand
	}
	if r.selection.Spec != nil {
		r.resp.TemplateSpecSource = r.selection.Spec.Source
		r.resp.TemplateSpecName = r.selection.Spec.Name
	}
	r.resp.Warnings = append(r.resp.Warnings, r.selection.Warnings...)
	// Host access the template states is the template's (ADR 0129 decision
	// 1) and only warned about; the deployment's own was judged above.
	r.resp.Warnings = append(r.resp.Warnings, deploy.HostAccessWarnings(deploy.DockerArgHostAccess(r.selection.dockerArgs()))...)
	r.resp.Warnings = append(r.resp.Warnings, deploy.HostAccessWarnings(deploy.EnvHostAccess(r.selection.Env))...)
	r.resp.Warnings = append(r.resp.Warnings, hostAccessWarnings...)
	// Card selection keys, vendor runtime options and annotations are
	// accepted from either layer and warned about (ADR 0129 decisions 2
	// and 8).
	r.resp.Warnings = append(r.resp.Warnings, deploy.LaunchLayerWarnings(r.selection.Env, r.selection.dockerArgs())...)
	r.resp.Warnings = append(r.resp.Warnings, deploy.LaunchLayerWarnings(ownOverrides.Env, ownOverrides.DockerArgs)...)
	if requestsNVIDIASlice(r.req) {
		// No request sets a compute limit, so only the keys that are
		// always the platform's are dropped (GWKS-898).
		r.resp.Warnings = append(r.resp.Warnings, deploy.PartitionLimitEnvWarnings(r.selection.Env, false)...)
		r.resp.Warnings = append(r.resp.Warnings, deploy.PartitionLimitEnvWarnings(ownOverrides.Env, false)...)
	}
	// A placement read failure was collected above; the zero placement keeps
	// the rest of the answer renderable.
	r.pool, r.poolErr = requestPool(r.req)
	r.placement = evaluationPlacement(r.req)
	if r.selection.CandidateSpecs != nil {
		// Without a chosen spec there is no launch to materialize. Keep the
		// stated image for driver eligibility and leave the form as entered.
		r.resp.Image = r.req.Image
		r.writeFieldErrors()
		return false
	}
	return true
}

// keepsEvaluationOnPlacementRefusal reports whether a failed automatic
// placement still leaves a preview worth answering: a non-PD request the form
// can fix by stating degrees. A PD request and an unreadable placement answer
// only their field error, as before.
func keepsEvaluationOnPlacementRefusal(req *dto.DeployRequest, err error) bool {
	if pd, pdErr := placementPD(req); pdErr != nil || pd != nil {
		return false
	}
	for _, code := range []string{
		messages.ErrorAutoPlacementTPRequired,
		messages.ErrorUnitPlacementNone,
		messages.ErrorDistributedParallelIndivisible,
	} {
		if containsProductCode(err, code) {
			return true
		}
	}
	return false
}

// settleImageVendor applies the image's vendor to the draft as a create or
// the edit it previews would (settleImageVendor, SettleEditedImageVendor).
// Previewing an edit reads the deployment once; a deployment gone is
// previewed as a new one.
func (r *evaluateState) settleImageVendor() error {
	if r.excludeDeployment == 0 {
		return r.s.settleImageVendor(r.req)
	}
	dep, err := r.s.d.Store.GetDeployment(r.excludeDeployment)
	if errors.Is(err, store.ErrNotFound) {
		return r.s.settleImageVendor(r.req)
	}
	if err != nil {
		return internal(err)
	}
	// Clearing the image in an edit keeps the stored image on PUT.
	if strings.TrimSpace(r.req.Image) == "" {
		r.req.Image = dep.Image
	}
	_, err = r.s.SettleEditedImageVendor(r.req, dep, nil)
	return err
}
