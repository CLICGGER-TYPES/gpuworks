package deploy

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	placementeval "gpuworks.ai/gpuworks/internal/server/placement"
)

type Mount = proto.MountSpec
type EnvLayers = proto.LaunchEnvLayers

// DefaultModelMount is the container path a deployment's weights are mounted
// at unless a template component or an override names another one. It is the
// deployment-side contract shared by the resolver, the runtime preview and the
// controller.
const DefaultModelMount = "/model"

// DefaultMasterPort is the port a distributed launch's master rank listens on
// when the request names none. It is the deployment-side fact the form and the
// preflight read instead of carrying their own literals.
const DefaultMasterPort = 29500

// ResolveLaunchInput contains the authoritative inputs to launch resolution:
// the engine and its parameters, the selected template's launch fields,
// placement output and the deployment's container overrides. It is
// intentionally an input object rather than another runtime representation:
// only ResolvedLaunch may leave this package.
// TargetValidationMode separates capability collection from concrete allocation.
type TargetValidationMode uint8

const (
	ValidateTargetCapabilities TargetValidationMode = iota
	ValidateAssignedTarget
	CollectTargetCapabilities
)

type ResolveLaunchInput struct {
	// Startup budgets are supplied by the calling policy, after which this
	// resolver coordinates them with the final managed engine environment.
	StartTimeoutSec        int
	DefaultStartTimeoutSec int
	TargetValidation       TargetValidationMode
	Engine                 Engine
	Params                 Params
	ContainerOverrides     ContainerOverrides

	// TemplateStartTimeoutSec is the selected template spec's
	// start_timeout_sec: it replaces DefaultStartTimeoutSec, and an explicit
	// StartTimeoutSec replaces it. Zero when the spec states none.
	TemplateStartTimeoutSec int

	// ComponentModelMount is the template component's primary mount; it
	// replaces DefaultModelMount, and an override may not contradict it.
	ComponentModelMount string
	// Image is the effective runtime image selected for this launch. Fixed
	// release images can require a runtime-specific compatibility overlay.
	Image           string
	Entrypoint      []string
	PreStartArgv    []string
	PreStartScript  string
	RuntimeAssets   []proto.RuntimeAsset
	ComponentMounts []proto.MountSpec
	// ModelPaths is where each model an extra mount row names is on the
	// launch's node (ContainerMount.ModelID). A preview leaves it empty and
	// the rows show ModelMountPlaceholder.
	ModelPaths  map[uint]string
	APIContract any
	// PlacementVariables are the placement resolver's variables; the launch
	// adds the facts it owns (launchVariables) before expanding the template.
	PlacementVariables map[string]any
	// AllowUnresolved is set by a preview whose placement is not settled: the
	// variables it cannot state yet stay symbolic instead of failing.
	AllowUnresolved bool
	// StoredLaunch is set by the launch of a deployment as it is stored and by
	// every trial of that launch (the controller's, a scale or a failover's),
	// never by a create, an evaluation or an edit. A manual script stored
	// before scripts were held to the assigned GPUs still starts as it did;
	// the mismatch is refused when the deployment is next written.
	StoredLaunch bool
	HealthPath   string
	// ModelWeightBytes is the estimator's weight total for this deployment. It
	// is the input to the KV disk tier's automatic capacity ceiling and to the
	// decision to skip the startup sleep prewarm under a memory limit
	// (skipSleepPrewarm), which the L1 sleep refusal repeats from the same
	// figure as the controller records it with the instance
	// (planning.LaunchWeightBytes); a caller that has no estimate leaves it
	// zero, and the mount goes out without a size hint and the prewarm is not
	// skipped.
	ModelWeightBytes int64
	// TemplateShmBytes is the /dev/shm size the selected template spec states
	// (shm_bytes); zero when the deployment has no template or the spec states
	// none. See launchShmBytes for how it combines with the engine default, the
	// CPU KV tier and the deployment's own shm_bytes.
	TemplateShmBytes int64
	// TemplateMemlockUnlimited is the selected template spec's
	// memlock_unlimited: the container starts with --ulimit memlock=-1:-1
	// unless the deployment's own docker args state a memlock ulimit.
	TemplateMemlockUnlimited bool
	// TemplateDockerBridge keeps the workload off the host network.
	TemplateDockerBridge bool
	// TemplateDockerArgs is the selected template spec's own docker_args: a
	// template layer applied before the deployment's own docker args and the
	// platform's (compute network, memlock), the same position shm_bytes and
	// memlock_unlimited take. Empty when the deployment has no template or the
	// spec states none.
	TemplateDockerArgs []string
	// TemplateDirs are the selected template spec's writable directories
	// (spec dirs); each becomes a managed mount (managedDirMounts).
	TemplateDirs []ManagedDir
	// ManagedDirGroup is the deployment's managed directory group key
	// (proto.ManagedDirGroupKey); empty for a deployment not created yet.
	ManagedDirGroup string
	// Resources are the layers the container's CPU and memory limits come
	// from (ADR 0121): the deployment's, its template snapshot's and the
	// site default per card, resolved for Params.AssignedGPUs cards.
	Resources ResourceLayers

	// stated is filled in for ResolveStatedLaunch, nil for any other caller.
	stated *StatedLaunch
}

// ResolveLaunch is the only public path that merges catalog facts, image
// defaults, deployment choices and placement output into an executable launch.
// Preview and controller must both call it.
func ResolveLaunch(input ResolveLaunchInput) (ResolvedLaunch, error) {
	launch, _, err := ResolveLaunchWithWarnings(input)
	return launch, err
}

// ResolveLaunchWithWarnings is ResolveLaunch plus what the platform cannot
// prove about the launch: warnings never fail it, and a caller that has
// somewhere to show them (the evaluation) does.
func ResolveLaunchWithWarnings(input ResolveLaunchInput) (ResolvedLaunch, []messages.Warning, error) {
	if input.Engine == nil {
		return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: engine is required")
	}
	if err := validateLaunchNetwork(input); err != nil {
		return ResolvedLaunch{}, nil, err
	}
	overrides := input.ContainerOverrides
	command, err := ResolveEffectiveCommand(overrides, input.Entrypoint)
	if err != nil {
		return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
	}
	modelMount := DefaultModelMount
	if component := strings.TrimSpace(input.ComponentModelMount); component != "" {
		if overrides.ModelMountPath != "" && overrides.ModelMountPath != component {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: cannot override component primary mount %s with %s", component, overrides.ModelMountPath)
		}
		modelMount = component
	}
	if overrides.ModelMountPath != "" {
		modelMount = overrides.ModelMountPath
	}

	params := input.Params
	entrypoint := append([]string(nil), input.Entrypoint...)
	preStartArgv := append([]string(nil), input.PreStartArgv...)
	preStartScript := input.PreStartScript
	if command.Mode == CommandEngine && strings.TrimSpace(overrides.CmdDisplay) == "" {
		if err := requireTemplateVariables(input.Engine, params.TemplateArgs, entrypoint, preStartArgv, []string{preStartScript}, envValues(params.TemplateEnv)); err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
		}
	}
	if input.TemplateDockerBridge && params.Host == "" {
		params.Host = "0.0.0.0"
	}
	variables := launchVariables(input.Engine, params, modelMount, input.PlacementVariables, input.AllowUnresolved)
	if input.stated != nil {
		variables[placementeval.VarModelPath] = params.ModelPath
	}
	expand := func(values []string) ([]string, error) {
		if params.Symbolic {
			// The rank-owned names stay ${NAME}: the manual script they end
			// up in is expanded again for each rank.
			return placementeval.Expand(values, variables, true)
		}
		return expandValues(values, variables, input.AllowUnresolved)
	}
	params.TemplateArgs, err = expand(params.TemplateArgs)
	if err == nil {
		params.TemplateEnv, err = placementeval.ExpandMap(params.TemplateEnv, variables, input.AllowUnresolved || params.Symbolic)
	}
	if err == nil {
		entrypoint, err = expand(entrypoint)
	}
	if err == nil {
		preStartArgv, err = expand(preStartArgv)
	}
	if err == nil && preStartScript != "" {
		preStartScript, err = expandScript(preStartScript, variables, input.AllowUnresolved || params.Symbolic)
	}
	if err != nil {
		return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch variables: %w", err)
	}
	var allocatorRewrite ascendAllocatorRewrite
	if input.Engine.Name() == EngineVLLM {
		if allocatorRewrite, err = prepareVLLMSleepable(&params); err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
		}
	}

	// The adapter cannot infer a later entrypoint override. Only inject its
	// priority flags into a final command with a verified LLM contract.
	if params.PriorityScheduling && PrioritySchedulingCommandRefusal(input.Engine.Name(), params.Vendor, params.PD != nil, params.TemplateArgs, params.ExtraArgs, overrides, entrypoint) != nil {
		params.PriorityScheduling = false
	}
	built := input.Engine.Build(params)
	for _, extra := range []map[string]string{computeNetworkEnv(params), runveilEnv(input.Engine.Name(), params), peersEnv(params)} {
		if len(extra) == 0 {
			continue
		}
		if built.Env == nil {
			built.Env = map[string]string{}
		}
		for k, v := range extra {
			built.Env[k] = v
		}
	}
	mode := command.Mode
	manualScript := ManualScript(overrides)
	var commandArgv []string
	if manualScript == "" {
		commandArgv, err = parseOptionalCommand(ParamFieldContainerCmd, overrides.CmdDisplay)
		if err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch command: %w", err)
		}
	}

	finalEntrypoint := command.Entrypoint
	// Template variables are expanded above; preserve that expanded form when
	// the template remains the effective entrypoint.
	if command.templateEntrypoint {
		finalEntrypoint = entrypoint
	}
	if mode == CommandManual {
		// A manual command shares the template's variables: the names this
		// launch states are replaced here, per rank, and every other ${NAME}
		// is the shell's.
		if manualScript != "" {
			manualScript = expandManualCommand([]string{manualScript}, variables)[0]
		}
		commandArgv = expandManualCommand(commandArgv, variables)
	}
	if input.stated != nil {
		input.stated.Script = manualScript
	}
	launch := AssembleCommand(input.Engine, built, ImageCommand{
		Mode:          mode,
		Entrypoint:    finalEntrypoint,
		Cmd:           commandArgv,
		KeepSystemEnv: params.multiRank(),
	})
	for key, value := range built.EnvLayers.Template {
		launch.Env[key] = value
	}
	// env_unset removes what any lower layer set; the deployment's own values
	// still apply after it.
	for _, key := range overrides.EnvUnset {
		delete(launch.Env, strings.TrimSpace(key))
	}
	for key, value := range overrides.Env {
		launch.Env[key] = value
	}
	// An empty value states nothing, and Ascend's runtime fails when its
	// platform-owned keys are set at all (GWKS-965).
	dropEmptyPlatformOwnedEnv(launch.Env)
	if err := validateVLLMSleepableEnv(input.Engine.Name(), params, launch.Env); err != nil {
		return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
	}
	if strings.TrimSpace(overrides.CmdDisplay) != "" {
		launch.Argv = append([]string(nil), commandArgv...)
		if mode == CommandManual && manualScript == "" && len(launch.Entrypoint) == 0 && len(commandArgv) > 0 {
			launch.Entrypoint = append([]string(nil), commandArgv[:1]...)
			launch.Argv = append([]string(nil), commandArgv[1:]...)
		}
	}
	if mode == CommandEngine && len(finalEntrypoint) > 0 {
		if strings.TrimSpace(overrides.CmdDisplay) != "" {
			// A deployment command override is the complete argv. Replacing the
			// executable must not re-extract parameters from the adapter command
			// and overwrite that explicit argv.
			launch.Entrypoint = append([]string(nil), finalEntrypoint...)
		} else {
			// Engine mode starts from the adapter-built command, so its effective
			// entrypoint still needs to replace the adapter executable while
			// retaining the adapter-generated model and engine parameters.
			launch = WithEntrypoint(input.Engine, launch, finalEntrypoint)
		}
	}
	if manualScript != "" {
		// The command editor takes ownership of the complete startup script,
		// including preparation. Running template preparation again here would
		// execute the same side effects twice after switching to manual mode.
		if overrides.CommandIncludesPreparation {
			preStartArgv = nil
			preStartScript = ""
		}
		// A complete manual command owns the executable as well as its arguments,
		// including when the inference template normally supplies an entrypoint.
		launch.Entrypoint = []string{"/bin/sh"}
		manualScript = replaceManualCommandPort(manualScript, params.APIPort)
		manualScript = replaceManualServedName(manualScript, params.EngineServedName())
		// Export assignments from the readable environment section before the
		// launch command runs. This also keeps command text created by older UIs
		// executable without rewriting the persisted override.
		launch.Argv = []string{"-c", "set -a\n" + manualScript}
	}

	if modelMount != DefaultModelMount {
		launch.Entrypoint = ReplaceModelPathArgs(launch.Entrypoint, DefaultModelMount, modelMount)
		launch.Argv = ReplaceModelPathArgs(launch.Argv, DefaultModelMount, modelMount)
	}
	launch.CommandMode = string(mode)
	launch.PreStartArgv = preStartArgv
	launch.PreStartScript = preStartScript
	if input.stated != nil {
		input.stated.PreStartScript = preStartScript
	}
	launch.RuntimeAssets = append([]proto.RuntimeAsset(nil), input.RuntimeAssets...)
	launch.EnvLayers = proto.LaunchEnvLayers{
		System:   cloneEnv(built.Env),
		Template: cloneEnv(built.EnvLayers.Template),
		User:     cloneEnv(overrides.Env),
	}
	engram := inspectEngramLaunch(launch.Entrypoint, launch.Argv)
	engramShared := engram.state.shared
	launch.DockerArgs = launchDockerArgs(input.TemplateDockerArgs, overrides.DockerArgs, params, input.TemplateMemlockUnlimited || engramShared)
	launch.DockerArgs = withEngramSharedMemoryDockerArgs(launch.DockerArgs, engram.args)
	shmDefault := input.Engine.Profile().ShmBytes
	if engramShared && shmDefault < engramSharedMemoryDefaultBytes {
		shmDefault = engramSharedMemoryDefaultBytes
	}
	// The CPU KV tier lives in /dev/shm, so the size follows the tier the
	// command was built with; see launchShmBytes for the rule.
	kvCPUTier := launchKVCPUTierBytes(input.Engine, params.Quick, command, overrides)
	launch.ShmBytes, err = launchShmBytes(shmDefault, input.TemplateShmBytes, input.TemplateDockerArgs, overrides, kvCPUTier, input.StoredLaunch)
	if err != nil {
		return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
	}
	var resourceWarnings []messages.Warning
	launch.Resources, resourceWarnings, err = launchResources(input.Resources, input.Engine.Name(), params, launch.ShmBytes, kvCPUTier,
		launchCPUOffloadBytes(input.Engine, params.Quick, command, overrides))
	if err != nil {
		return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
	}
	launch.SkipSleepPrewarm = skipSleepPrewarm(params, launch.Resources, input.Engine.Name(), input.ModelWeightBytes, kvCPUTier)
	launch.Mounts = convertMounts(overrides.ExtraMounts, input.ModelPaths)
	launch.Mounts = append(launch.Mounts, input.ComponentMounts...)
	// The disk KV tier writes into a container path that has to survive the
	// container and stay measurable, so the launch asks the agent for a managed
	// host directory there. Appending last means a user mount on the same target
	// is reported as the conflict it is rather than silently shadowed.
	if mount, needed := kvDiskMount(params.Quick, input.ModelWeightBytes); needed {
		launch.Mounts = append(launch.Mounts, mount)
	}
	launch.Mounts = append(launch.Mounts, managedDirMounts(input.TemplateDirs, input.ManagedDirGroup)...)
	launch.Mounts = append(launch.Mounts, computeNetworkMounts(params)...)
	// The agent mounts the platform's own files (the peers file, the
	// pre-start wrapper) under proto.PlatformFileDir, so no other mount may
	// reach into it.
	launch.Peers = peersFile(params)
	if err := validateResolvedMounts(launch.Mounts, modelMount, platformFilePaths(launch.Peers != nil, input.StoredLaunch)); err != nil {
		return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch mounts: %w", err)
	}
	launch.ModelMount = modelMount
	launch.HealthPath = input.HealthPath
	launch.PlacementVariables = cloneVariables(input.PlacementVariables)
	if raw, ok := input.APIContract.(json.RawMessage); ok {
		launch.APIContract = append(json.RawMessage(nil), raw...)
	} else if input.APIContract != nil {
		launch.APIContract, err = json.Marshal(input.APIContract)
		if err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch API contract: %w", err)
		}
	}
	if len(launch.APIContract) > 0 {
		var contract struct {
			HealthEndpoint string `json:"health_endpoint"`
			HealthProbe    string `json:"health_probe"`
		}
		if err := json.Unmarshal(launch.APIContract, &contract); err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch API contract: %w", err)
		}
		if strings.TrimSpace(contract.HealthEndpoint) != "" {
			launch.HealthPath = strings.TrimSpace(contract.HealthEndpoint)
		}
		if strings.TrimSpace(contract.HealthProbe) == proto.HealthProbeResponds {
			launch.HealthProbe = proto.HealthProbeResponds
		}
	}
	// The engine's last word over the fully merged launch, before the merged
	// result is validated.
	launch = hooks(input.Engine).FinalizeLaunch(launch)
	compat := ascendRuntimeCompatFor(input.Engine.Name(), input.Image, params.RuntimeDriver, launch.Env)
	preCompatScript := launch.PreStartScript
	launch.PreStartScript = appendAscendRuntimeCompatibilityScript(compat, launch.PreStartScript)
	// A launch that is only judged never starts, and its variables may be
	// references or values for other cards.
	if input.stated == nil {
		if err := rejectUnrunnableLaunch(launch, input.Image, compat, preCompatScript); err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
		}
		// A create request with automatic placement has no GPU count yet. Validate
		// the concrete topology after scheduling; applying the temporary builder TP
		// of one here would reject a valid multi-GPU template before placement.
		if err := checkDistributedTemplateTP(input, launch, mode); err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
		}
	}
	if !(input.AllowUnresolved && params.AssignedGPUs <= 0 && params.TensorParallel <= 0) {
		if err := validateEngineTopology(input.Engine, launch, params, !input.StoredLaunch); err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
		}
	}
	if err := validateKVBackendLaunch(input.Engine, params); err != nil {
		return ResolvedLaunch{}, nil, err
	}
	if err := ValidateImageMooncake(input.Image, params.ImageCapabilities, params.PD); err != nil {
		return ResolvedLaunch{}, nil, err
	}
	if err := ValidateImageDGPUMemoryQuota(input.Image, params.ImageCapabilities, params.VRAMLimitBytes); err != nil {
		return ResolvedLaunch{}, nil, err
	}
	launch.RequestedFeatures = ResolveRequestedFeatures(input.Engine.Name(), launch, params)
	var targetErr error
	if input.TargetValidation == CollectTargetCapabilities {
		targetErr = nil
	} else if input.TargetValidation == ValidateTargetCapabilities ||
		(input.AllowUnresolved && params.AssignedGPUs <= 0 && params.TensorParallel <= 0) {
		// A preview the scheduler has not placed has no cards to state yet.
		// Asking for them here would answer with "select devices" in place of
		// the schedule's own reason; a placed launch is still checked below.
		targetErr = ValidateTargetFeatures(input.Engine.Name(), launch, params)
	} else {
		targetErr = ValidateTargetLaunch(input.Engine.Name(), launch, params)
	}
	if targetErr != nil {
		return ResolvedLaunch{}, nil, targetErr
	}
	warnings := append(launchWarnings(launch, params, input.Image, compat, engram), resourceWarnings...)
	if warning, ok := allocatorRewrite.warning(launch.Env); ok {
		warnings = append(warnings, warning)
	}
	if manualScript != "" && !params.Headless && !ManualCommandStatesPort(overrides.CmdDisplay) {
		launch.APIPortUnstated = true
		warnings = append(warnings, messages.NewWarning(messages.WarningManualCommandPortUnstated, ManualCommandPortFix()))
	}
	launch.EngineAPIKey = EngineAPIKey(input.Engine.Name(), launch)
	warnings = append(warnings, EngineAPIKeyWarnings(input.Engine.Name(), launch)...)
	if input.stated == nil {
		if err := resolveStartupBudget(input, &launch); err != nil {
			return ResolvedLaunch{}, nil, fmt.Errorf("resolve launch: %w", err)
		}
	}
	return launch, warnings, nil
}

// manualCommandPortFlag is the API port flag of a manual command that
// replaceManualCommandPort rewrites to the assigned port, whatever the engine:
// the manual command contract of ADR 0020 decision 6.
const manualCommandPortFlag = "--port"

var manualCommandPortPattern = regexp.MustCompile(`(?m)(^|[ \t])` + regexp.QuoteMeta(manualCommandPortFlag) + `(?:[ \t]+|=)([^ \t\r\n;|&]+)`)
var manualCommandServedNamePattern = regexp.MustCompile(`(?m)(^|[ \t])--served-model-name(?:[ \t]+|=)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^ \t\r\n;|&]+)`)

// replaceManualCommandPort keeps the manually edited engine command aligned
// with the host port reserved later by the scheduler. The deploy preview uses
// 30000 before a concrete instance exists, while retries and concurrent
// deployments can receive another port.
func replaceManualCommandPort(command string, port int) string {
	if port <= 0 {
		return command
	}
	return manualCommandPortPattern.ReplaceAllString(command, "${1}"+manualCommandPortFlag+" "+strconv.Itoa(port))
}

// replaceManualServedName applies a configured engine alias to a manual launch.
func replaceManualServedName(command, servedName string) string {
	if strings.TrimSpace(servedName) == "" {
		return command
	}
	quoted := "'" + strings.ReplaceAll(servedName, "'", "'\"'\"'") + "'"
	return manualCommandServedNamePattern.ReplaceAllString(command, "${1}--served-model-name "+quoted)
}

// validateResolvedMounts is the launch's half of the one container path rule
// (proto.ContainerPathsOverlap): every mount the launch makes - the model,
// components, assets, template dirs, the KV disk tier, the deployment's own
// rows and the compute network's files - is a valid target, and no two are the
// same path or nest. A template's own paths were already checked against each
// other at import (inferencecatalog.validateContainerPaths). reserved are the
// paths the agent mounts the platform's own files at (platformFilePaths): no
// mount may overlap one.
func validateResolvedMounts(mounts []proto.MountSpec, modelMount string, reserved []string) error {
	modelMount = path.Clean(strings.TrimSpace(modelMount))
	if err := reservedMountTarget(modelMount, reserved); err != nil {
		return err
	}
	seen := []string{modelMount}
	for _, mount := range mounts {
		target := strings.TrimSpace(mount.Target)
		if target == "" || !strings.HasPrefix(target, "/") || path.Clean(target) != target || target == "/" {
			return fmt.Errorf("invalid target %q", mount.Target)
		}
		if err := reservedMountTarget(target, reserved); err != nil {
			return err
		}
		for _, existing := range seen {
			if existing == target {
				return messages.NewProductError(messages.ErrorMountTargetDuplicate,
					fmt.Sprintf("two mounts target %s inside the container", target),
					map[string]any{"target": target})
			}
			if proto.ContainerPathsOverlap(existing, target) {
				parent, child := existing, target
				if len(child) < len(parent) {
					parent, child = child, parent
				}
				return messages.NewProductError(messages.ErrorMountTargetNested,
					fmt.Sprintf("nested mount targets %q and %q overlap", parent, child),
					map[string]any{"parent": parent, "child": child})
			}
		}
		seen = append(seen, target)
	}
	return nil
}

// reservedMountTarget refuses a mount target that overlaps a path the
// platform keeps for its own files, with MOUNT_TARGET_RESERVED.
func reservedMountTarget(target string, reserved []string) error {
	for _, keep := range reserved {
		if proto.ContainerPathsOverlap(keep, target) {
			return messages.NewProductError(messages.ErrorMountTargetReserved,
				fmt.Sprintf("mount target %q overlaps %s, which the platform keeps for the files it provides", target, keep),
				map[string]any{"target": target, "reserved": keep})
		}
	}
	return nil
}

func parseOptionalCommand(field, value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	return ParseCommandDisplay(field, value)
}

func cloneVariables(values map[string]any) map[string]any {
	result := make(map[string]any, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

// ReplaceModelPathArgs updates positional and --model/--model-path forms.
func ReplaceModelPathArgs(args []string, from, to string) []string {
	if len(args) == 0 || from == to {
		return append([]string(nil), args...)
	}
	out := append([]string(nil), args...)
	for i := range out {
		if out[i] == from {
			out[i] = to
		}
		for _, flag := range []string{"--model=", "--model-path="} {
			if len(out[i]) > len(flag) && out[i][:len(flag)] == flag && out[i][len(flag):] == from {
				out[i] = flag + to
			}
		}
		if (out[i] == "--model" || out[i] == "--model-path") && i+1 < len(out) && out[i+1] == from {
			out[i+1] = to
		}
	}
	return out
}
