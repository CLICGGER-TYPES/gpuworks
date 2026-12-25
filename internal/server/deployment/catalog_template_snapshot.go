package deployment

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/dockerlimits"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

// Runtime fields belong to the deployment's immutable selection, not the
// catalog row that an administrator may have updated since it started.
func templateSpecFromSnapshot(selection deploy.CatalogSelection, image string) (inferencecatalog.InferenceSpec, error) {
	if selection.WeightProvider == "" || selection.WeightRepoID == "" || selection.Quantization == "" {
		return inferencecatalog.InferenceSpec{}, templateexport.Unavailable(templateexport.ReasonLaunchMissing, nil)
	}
	if len(selection.Components) > 0 {
		return inferencecatalog.InferenceSpec{}, templateexport.Unavailable(templateexport.ReasonComponents, nil)
	}
	spec := inferencecatalog.InferenceSpec{
		Name: selection.SpecName, Scenario: selection.Scenario, Engine: selection.Engine, Image: selection.Image,
		ImageSources: selection.ImageSourcesFor(image),
		Weights: inferencecatalog.Weights{Quantization: selection.Quantization, Sources: []inferencecatalog.WeightSource{{
			Provider: selection.WeightProvider, RepoID: selection.WeightRepoID, Revision: selection.WeightRevision, Subfolder: selection.WeightSubfolder,
		}}},
		WeightBytes: selection.WeightBytes, RuntimeWeightBytes: selection.RuntimeWeightBytes,
		Args: selection.ExtraArgs, Env: selection.Env,
		Entrypoint: selection.Entrypoint, PreStartArgv: selection.PreStartArgv, PreStartScript: selection.PreStartScript,
		PDMode: pdmode.CanonicalName(selection.PDMode), ShmBytes: selection.ShmBytes, MemlockUnlimited: selection.MemlockUnlimited, StartTimeoutSec: selection.StartTimeoutSec, DockerArgs: selection.DockerArgs, Dirs: selection.Dirs,
		CPULimitMillis: selection.CPULimitMillis, MemoryLimitBytes: selection.MemoryLimitBytes,
	}
	for _, field := range []struct {
		raw json.RawMessage
		out any
	}{{selection.Placement, &spec.Placement}, {selection.APIContract, &spec.API}} {
		if len(field.raw) > 0 {
			if err := json.Unmarshal(field.raw, field.out); err != nil {
				return inferencecatalog.InferenceSpec{}, err
			}
		}
	}
	return spec, nil
}

// sameExecutable reports that planned starts what actual started, under the
// same container limits (ADR 0121).
func sameExecutable(actual, planned proto.ResolvedLaunch) bool {
	actualArgs, sameLimits := actual.DockerArgs, sameResources(actual.Resources, planned.Resources)
	if actual.Resources == nil {
		// A launch resolved before limits were typed fields stated them in
		// its docker args, which the upgrade moved into the fields: it ran
		// under the limits a replay now states as fields.
		if kept, legacy, _ := dockerlimits.Split(actual.DockerArgs); legacy != (dockerlimits.Limits{}) {
			actualArgs = kept
			sameLimits = planned.Resources != nil && planned.Resources.CPUMillis == legacy.CPUMillis && planned.Resources.MemoryBytes == legacy.MemoryBytes
		}
	}
	if !slices.EqualFunc(actual.RuntimeAssets, planned.RuntimeAssets, func(a, b proto.RuntimeAsset) bool {
		return a.File == b.File && a.UnpackTo == b.UnpackTo && a.SHA256 == b.SHA256
	}) {
		return false
	}
	return slices.Equal(actual.Entrypoint, planned.Entrypoint) && slices.Equal(actual.Argv, planned.Argv) &&
		slices.Equal(actual.PreStartArgv, planned.PreStartArgv) && actual.PreStartScript == planned.PreStartScript &&
		maps.Equal(actual.Env, planned.Env) && slices.Equal(actualArgs, planned.DockerArgs) &&
		actual.ShmBytes == planned.ShmBytes && sameLimits &&
		slices.Equal(actual.Mounts, planned.Mounts) && actual.ModelMount == planned.ModelMount
}

// sameResources compares the container limits two launches resolved, with
// their sources: a spec that would start the container under other limits
// does not describe what runs.
func sameResources(a, b *proto.ContainerResources) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Replay has no access to the template being assembled. Each rank is
// checked against its own allocation and the same deployment settings.
type templateReplay struct {
	dep          *store.Deployment
	requirements map[string][]string
	model        *store.Model
	image        string
	imageKV      deploy.ImageKVOffload
	command      templateexport.Command
	multiNode    *parallelism.MultiNodeShape
	site         deploy.SiteResourceDefault
}

// A saved edit can intentionally leave old instances running (apply=none).
// Re-resolve current inputs against the captured allocation, never reschedule,
// and refuse a document that would describe a different executable generation.
func (r templateReplay) verify(rank templateRank, allocation templateAllocation, desired *proto.InstanceDesiredState) error {
	dep, instance := r.dep, rank.instance
	if desired.UUID != instance.UUID || desired.DeploymentID != dep.ID || desired.Image == "" || len(desired.Entrypoint)+len(desired.Argv) == 0 {
		return templateexport.Unavailable(templateexport.ReasonLaunchMissing, nil)
	}
	if desired.Image != r.image || (dep.Image != "" && dep.Image != desired.Image) || (desired.Engine != "" && desired.Engine != dep.Engine) || desired.VRAMLimitBytes != dep.VRAMLimitBytes {
		return templateexport.Unavailable(templateexport.ReasonLaunchChanged, nil)
	}
	request, _, _, err := planning.DeploymentLaunch(dep, r.requirements, allocation.node, r.model, nil)
	if err != nil {
		return err
	}
	request.ImageKV = r.imageKV
	if err := rank.apply(&request, desired); err != nil {
		return err
	}
	parallel, err := deploy.LaunchParallelism(dep.Engine, desired.ResolvedLaunch)
	if err != nil {
		if request.Placement.TP == 0 && len(deploy.TPFlagsForEngine(dep.Engine)) > 0 && r.command.ManualCommand == "" {
			return templateexport.Unavailable(templateexport.ReasonLaunchMissing, nil)
		}
		// A dialect-free Serve Adapter may not expose any TP flag, and a
		// manual script need not state one. Captured resolver variables take
		// precedence, and complete executable comparison below proves any
		// allocation-derived expansion we use.
		parallel = request.Placement.Parallelism(1).Assigned(len(allocation.indexes))
	}
	stated := request.Placement.Parallelism(request.Topology.NNodes)
	parallel.NNodes = request.Topology.NNodes
	if stated.TP > 0 {
		parallel.TP = stated.TP
	}
	if request.Placement.PP > 0 || request.Topology.NNodes <= 1 {
		parallel.PP = stated.Normalized().PP
	}
	if rank.unit.MultiNode() && request.PD == nil {
		p, err := planning.DeploymentParallelism(dep, request.Placement)
		if err != nil {
			return err
		}
		parallel.DP = p.Normalized().DP
	}
	if r.multiNode != nil && (parallel.TP != r.multiNode.TP || parallel.Normalized().PP != r.multiNode.PP) {
		return templateexport.Unavailable(templateexport.ReasonLaunchChanged, nil)
	}
	if len(rank.unit.Ranks) > 0 {
		perNode, err := parallel.GPUsPerNode()
		if err != nil || perNode != len(allocation.indexes) {
			return templateexport.Unavailable(templateexport.ReasonLaunchChanged, nil)
		}
	}
	if !slices.Equal(desired.GPUIdents, allocation.idents) {
		return templateexport.Unavailable(templateexport.ReasonLaunchChanged, nil)
	}
	indexes := allocation.indexes
	// Timeout edits are live policy changes, not a new container generation.
	// Replay the captured budget so they do not change the engine environment
	// used to verify this instance's immutable executable.
	request.StartTimeoutSec = 0
	request.DefaultStartTimeoutSec = desired.StartTimeoutSeconds
	request.Source.Image = r.image
	request.ModelMount = desired.ModelMount
	request.MetricsPort = desired.MetricsPort
	// The launch resolves the site default as the controller would now; a
	// default changed since this instance started is a different generation.
	request.SiteResources = r.site
	// Rebuild with the naming the captured launch used. An alias-less launch
	// carries no --served-model-name when it predates naming such launches
	// after the model mount, or when its host agent would have translated
	// that name (planning.LaunchRequest.ImplicitServedName); either way the
	// executable is unchanged. With an alias the flag is always present and
	// this is false, as it is for the controller.
	request.ImplicitServedName = deploy.ServedModelName(desired.ResolvedLaunch) == ""
	actual := desired.ResolvedLaunch
	reproduces := func(request planning.LaunchRequest) bool {
		plan, err := planning.ResolveAllocatedLaunch(request, indexes, len(indexes), parallel, desired.APIPort, desired.PlacementVariables, planning.ReadScheduleRecord(instance.ScheduleExpl).Breakdown.WeightBytes, false)
		return err == nil && sameExecutable(actual, plan.Resolved)
	}
	if !reproduces(request) {
		return templateexport.Unavailable(templateexport.ReasonLaunchChanged, nil)
	}
	// A command the spec states is proved the same way: a deployment of the
	// spec has none of its own, and starts on the spec's entrypoint,
	// pre-start steps and manual command instead. Refuse rather than write a
	// spec that would start something else.
	if r.command.Stated() {
		replay := request
		replay.Source.Overrides, replay.Selection = r.command.Replay(request.Source.Overrides, request.Selection)
		if !reproduces(replay) {
			return messages.NewProductError(deploy.ErrorLaunchNotExportable, "the exported command does not reproduce the instance's launch", map[string]any{"engine": dep.Engine})
		}
	}
	return nil
}

func captureServingLaunch(in *templateexport.Input, actual proto.ResolvedLaunch, unset []string, model *store.Model, selection *deploy.CatalogSelection) error {
	in.PlatformEnv = actual.EnvLayers.System
	// Keep raw snapshot variables portable. The comparison above proves their
	// expansion for this allocation; concrete EnvLayers would bake its port or
	// model path into a template intended for another allocation.
	in.TemplateEnv, in.UserEnv = maps.Clone(in.TemplateEnv), maps.Clone(in.UserEnv)
	for _, key := range unset {
		delete(in.TemplateEnv, strings.TrimSpace(key))
	}
	for _, env := range []map[string]string{in.TemplateEnv, in.UserEnv} {
		for key := range env {
			if _, present := actual.Env[key]; !present {
				delete(env, key)
			}
		}
	}
	// The serving launch owns the operations. Preserve the pinned spec's
	// monitoring, routes, and per-turn template kwargs when the launch only
	// records the operations.
	var api *inferenceapi.Contract
	if in.TemplateSpec != nil {
		api = in.TemplateSpec.API
	}
	if len(actual.APIContract) > 0 {
		launched, err := templateexport.LaunchedAPIContract(actual.APIContract, api)
		if err != nil {
			return err
		}
		api = launched
	}
	if api == nil {
		// Older instances without an API record fall back to the selected
		// spec above, then to the model as for a direct deployment.
		fallback := inferenceapi.ModelContract(model)
		if len(fallback.Operations) == 0 {
			return nil
		}
		api = &fallback
	}
	// An export becomes a new template with independent image provenance.
	// Keep the operations but drop promises made by the replaced adapter.
	if selection != nil && !selection.UsesValidatedImage(in.Image) {
		api.ChatContinuousUsageStats = nil
	}
	if in.TemplateSpec != nil {
		in.TemplateSpec.API = api
	} else {
		in.Model.Operations = api.Operations
	}
	return nil
}
