package deployment

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// checkRequest applies the rules the request alone answers, places automatic
// units and picks the node of an automatic draft.
func (c *createState) checkRequest() error {
	var err error
	if err := validateNames(c.req.Name, c.req.ServedName); err != nil {
		return invalid(err)
	}
	if strings.TrimSpace(c.req.TargetVendor) != "" && accelerator.NormalizeVendor(c.req.TargetVendor) == "" {
		return invalid(productError(messages.ErrorTargetVendorInvalid, "target_vendor is not supported", map[string]any{"vendor": c.req.TargetVendor}))
	}
	// A degree below one or a negative card index is refused by its path,
	// never read as unset (GWKS-582/589).
	if err := planning.RequestPlacementNumbers(c.req.Placement); err != nil {
		return invalid(err)
	}
	if err := c.s.settleImageVendor(c.req); err != nil {
		return err
	}
	c.unitsAuto, err = c.s.autoPlaceRequest(c.req)
	if err != nil {
		return unitPlacementKind(err)
	}
	defaultUnitStrategy(c.req)
	if err := ValidateReplicaShape(c.req); err != nil {
		return invalid(err)
	}
	if err := c.s.RequestPinnedReplicas(c.req); err != nil {
		return invalid(err)
	}
	if err := ValidateStartTimeout(c.req); err != nil {
		return invalid(err)
	}
	if err := ValidateContainerResources(c.req); err != nil {
		return invalid(err)
	}
	if err := ValidateHealthCheckThreshold(c.req); err != nil {
		return invalid(err)
	}
	if err := ValidateRequestContainerOverrides(c.req.ContainerOverrides, ""); err != nil {
		return invalid(err)
	}
	if err := c.s.ValidateMountModels(c.req); err != nil {
		return invalid(err)
	}
	if err := checkManualCommandRanks(c.req); err != nil {
		return invalid(err)
	}
	// Reject conflicting env/env_unset before automatic node picking and
	// distributed parallelism calculation, and check host access (ADR 0129).
	overrides, err := RequestContainerOverrides(c.req.ContainerOverrides)
	if err != nil {
		return invalid(DockerArgErrorFor(c.caller.Tenant, err))
	}
	if err := c.s.CheckContainerHostAccess(c.caller.Tenant, overrides, nil); err != nil {
		return err
	}
	c.pdReq, err = c.s.preparePDDeployRequest(c.req, "")
	if err == nil && c.pdReq != nil {
		c.pdReq.group, _, err = c.s.pdGroup(c.pdReq)
	}
	if err != nil {
		return invalid(err)
	}
	if err := c.s.pickAutomaticNode(c.ctx, c.caller.Tenant, c.req); err != nil {
		return err
	}
	return nil
}

// resolveTemplate settles the requirements, the template selection and the
// engine.
func (c *createState) resolveTemplate() error {
	var err error
	c.reqs, c.strategy, err = c.s.RequestPlacement(c.req)
	if err != nil {
		return err
	}
	c.profileNode, _ = c.s.d.Store.NodeWithGPUs(templateTargetNodeUUID(c.req.NodeUUID, c.req.NodeUUIDs))
	c.selection, err = c.s.applyTemplateDefaults(c.req, nodeTemplateHardware(c.profileNode))
	if err == nil {
		err = checkPDSpec(c.selection, c.req.Placement)
	}
	if err == nil && c.selection.ManualCommandDefault {
		// The spec's own command was checked when it was imported, against
		// the layout it was written for; this request may span more nodes.
		err = checkManualCommandRanks(c.req)
	}
	if err != nil {
		return invalid(err)
	}
	c.eng, err = deploy.SelectEngine(c.req.Engine)
	if err == nil {
		err = c.pdReq.checkEngine(c.eng.Name())
	}
	if err != nil {
		return invalid(err)
	}
	trimServedName(c.req)
	if err := c.s.CheckRequestedAPIPort(c.req, c.selection.ExtraArgs, 0); err != nil {
		return invalid(err)
	}
	return nil
}
