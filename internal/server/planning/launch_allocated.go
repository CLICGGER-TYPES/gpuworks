package planning

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ResolveAllocatedLaunch resolves executable fields for an existing allocation.
// It does no scheduling, estimates, I/O or resource admission. PlanLaunch calls
// it after scheduling; template export calls it with the instance's captured
// allocation. Only Params/Profile/LaunchInput/Resolved/Warnings of the returned
// plan are set.
func ResolveAllocatedLaunch(req LaunchRequest, indexes []int, assigned int, parallel parallelism.Spec, apiPort int, variables map[string]any, weightBytes int64, unresolved bool) (LaunchPlan, error) {
	if err := req.Selection.ValidatePlacementNodes(req.Topology.NNodes); err != nil {
		return LaunchPlan{}, err
	}
	plan := LaunchPlan{}
	gpu, err := launchGPU(req.Node, indexes)
	if err != nil {
		return plan, err
	}
	if err := checkDirectAllocation(req, indexes); err != nil {
		return plan, err
	}
	vendor := gpu.Vendor
	if vendor == "" {
		vendor = req.Node.GPUVendor
	}
	plan.Profile, err = deploy.ProfileForTargetImage(req.Engine, vendor, req.ImageKV, req.PD != nil)
	if err != nil {
		return plan, err
	}
	plan.Params = launchParams(req, gpu, assigned, parallel, apiPort)
	engine, err := deploy.SelectEngine(req.Engine)
	if err != nil {
		return plan, err
	}
	plan.LaunchInput = deploy.ResolveLaunchInput{
		StartTimeoutSec: req.StartTimeoutSec, DefaultStartTimeoutSec: req.DefaultStartTimeoutSec, TemplateStartTimeoutSec: req.Selection.StartTimeoutSec,
		Engine: engine, Params: plan.Params, Image: req.Source.Image, TargetValidation: deploy.ValidateAssignedTarget,
		ContainerOverrides: req.Source.Overrides, ComponentModelMount: componentModelMount(req),
		Entrypoint: req.Selection.Entrypoint, PreStartArgv: req.Selection.PreStartArgv,
		PreStartScript: req.Selection.PreStartScript, RuntimeAssets: req.Selection.RuntimeAssets,
		ComponentMounts: req.ComponentMounts, ModelPaths: req.ModelPaths, TemplateShmBytes: req.Selection.ShmBytes, TemplateMemlockUnlimited: req.Selection.MemlockUnlimited, TemplateDockerArgs: req.Selection.DockerArgs, TemplateDockerBridge: req.Selection.DockerBridge(),
		TemplateDirs: req.Selection.Dirs, ManagedDirGroup: req.Source.ManagedDirGroup,
		APIContract: req.APIContract, PlacementVariables: variables, AllowUnresolved: unresolved, StoredLaunch: req.AsStored,
		HealthPath: plan.Profile.HealthPath, ModelWeightBytes: weightBytes,
		Resources: req.ResourceLayers(),
	}
	plan.Resolved, plan.Warnings, err = deploy.ResolveLaunchWithWarnings(plan.LaunchInput)
	if err != nil || unresolved {
		return plan, err
	}
	if !placement.UsesLaunchParallelism(req.Selection.PlacementResolver()) {
		return plan, nil
	}
	if err := VerifyRankTopology(req.Engine, plan.Resolved, parallel, req.Node); err != nil {
		return plan, err
	}
	_, err = ResolveRankPlacement(context.Background(), req.Node, req.Placement, indexes, parallel, req.Selection.PlacementResolver())
	return plan, err
}

// VerifyRankTopology requires the final engine arguments to describe exactly
// the placement the template accepted, including equal-card-count reshapes.
func VerifyRankTopology(engine string, launch deploy.ResolvedLaunch, parallel parallelism.Spec, node *store.Node) error {
	expected := parallel.Normalized()
	effective, err := deploy.LaunchPlacementTopology(engine, launch, expected.NNodes)
	if err != nil {
		return err
	}
	if effective != expected {
		return messages.NewProductError(messages.ErrorLaunchTopologyMismatch, "effective launch topology differs from placement", map[string]any{
			"node": node.DisplayName(), "tp": effective.TP, "pp": effective.PP, "dp": effective.DP, "nnodes": effective.NNodes,
			"expected_tp": expected.TP, "expected_pp": expected.PP, "expected_dp": expected.DP, "expected_nnodes": expected.NNodes,
		})
	}
	return nil
}

// ResolveRankPlacement evaluates the rule against the cards on one named node.
// Card occupancy may change while queued, but these hardware facts cannot.
func ResolveRankPlacement(ctx context.Context, node *store.Node, selection Placement, indexes []int, parallel parallelism.Spec, resolver string) (map[string]any, error) {
	result, err := placement.Resolve(ctx, resolver, placementGPU(node, indexes, !selection.OperatorPinned(), parallel))
	if err != nil {
		return nil, err
	}
	if result.Reason != "" {
		return nil, messages.TemplateRankRejected(node.DisplayName(), result.Reason)
	}
	return result.Variables, nil
}
