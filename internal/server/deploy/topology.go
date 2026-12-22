package deploy

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// UsesDistributedTemplateTP reports whether the engine injects the
// deployment's topology in an ordinary distributed launch.
func UsesDistributedTemplateTP(engine string, mode CommandMode) bool {
	return mode != CommandManual && (engine == EngineVLLM || engine == EngineSGLang)
}

func checkDistributedTemplateTP(input ResolveLaunchInput, launch ResolvedLaunch, mode CommandMode) error {
	params := input.Params
	if params.NNodes <= 1 || params.PD != nil || !UsesDistributedTemplateTP(input.Engine.Name(), mode) {
		return nil
	}
	tp, err := placement.DistributedTensorParallel(input.PlacementVariables, params.AssignedGPUs)
	if err != nil || tp == 0 {
		return err
	}
	if params.TensorParallel > 0 && tp != params.TensorParallel {
		return messages.TemplateTPMismatch(tp, params.TensorParallel, "placement")
	}
	actual, stated, symbolic, err := topologyInteger(launchArguments(launch), hooks(input.Engine).TPFlags()...)
	if err != nil {
		return err
	}
	if stated && !symbolic && actual != tp {
		return messages.TemplateTPMismatch(tp, actual, "command")
	}
	return nil
}

// Data-parallel codes answer a stated data-parallel degree the assigned GPUs
// cannot run. Placement assigns GPUs for tensor × pipeline × data parallelism,
// so each engine's topology validator judges the degree against its own
// arithmetic and names the dictionary key the deploy form shows it beside.
const (
	// ErrorDataParallelGPUCount reports data-parallel replicas that each take
	// their own tensor × pipeline GPUs (vLLM, and SGLang without DP attention)
	// when the product does not equal the GPUs placement assigned.
	ErrorDataParallelGPUCount = "DATA_PARALLEL_GPU_COUNT"
	// ErrorDataParallelAttentionDivisor reports an SGLang DP-attention degree
	// that does not divide the tensor-parallel size it shares GPUs with.
	ErrorDataParallelAttentionDivisor = "DATA_PARALLEL_ATTENTION_DIVISOR"
)

// topologyFlagError is a topology flag whose value cannot be read: missing,
// not a positive integer, or stated twice with different values.
type topologyFlagError struct{ message string }

func (e *topologyFlagError) Error() string { return e.message }

func topologyFlagErrorf(format string, args ...any) error {
	return &topologyFlagError{message: fmt.Sprintf(format, args...)}
}

// dataParallelKey is the dictionary key that carries each engine's
// data-parallel flag.
const dataParallelKey = "data_parallel_size"

func dataParallelGPUCountError(engine string, dp, tp, pp, world int) error {
	required := tp * pp * dp
	flag := engineParams(engine)[dataParallelKey].Flag
	return messages.NewProductError(ErrorDataParallelGPUCount,
		fmt.Sprintf("data parallel %d × tensor parallel %d × pipeline parallel %d requires %d GPUs, but placement assigned %d; set %s to 1 or make the product equal %d", dp, tp, pp, required, world, flag, world),
		map[string]any{"key": dataParallelKey, "flag": flag, "dp": dp, "tp": tp, "pp": pp, "required": required, "assigned": world})
}

// validateEngineTopology holds the command a launch runs to the GPUs placement
// assigned. A manual command written as a shell script is judged by the one
// command in it that starts the engine (manualScriptEngineCommand): the engine
// reads the same flags whether the platform or the deployer wrote them, and a
// script that states a smaller world leaves assigned cards idle with nothing
// to show it. A script is the shell's, so only what that command states
// unambiguously is judged: a flag the shell still expands is symbolic, and one
// that cannot be read as a single value is left to the script. judgeScript is
// false for the launch of a stored deployment (ResolveLaunchInput.StoredLaunch).
func validateEngineTopology(engine Engine, launch ResolvedLaunch, params Params, judgeScript bool) error {
	judged := launch
	words, script := manualScriptEngineCommand(engine.Name(), launch)
	script = script && judgeScript
	if script {
		judged.Entrypoint, judged.Argv = nil, words
	}
	err := hooks(engine).ValidateTopology(judged, params)
	if err == nil {
		return nil
	}
	var unreadable *topologyFlagError
	if script && errors.As(err, &unreadable) {
		return nil
	}
	return fmt.Errorf("%s topology: %w", engine.Name(), err)
}

func assignedWorldSize(params Params) int {
	local := params.AssignedGPUs
	if local <= 0 {
		// A caller that assigned no GPUs (a preview before scheduling) launches
		// the per-node share its stated parallelism implies.
		local, _ = parallelism.Spec{TP: params.TensorParallel, PP: params.PipelineParallel, NNodes: params.NNodes}.GPUsPerNode()
	}
	if local <= 0 {
		local = 1
	}
	nodes := params.NNodes
	if nodes <= 0 {
		nodes = 1
	}
	return local * nodes
}

func launchArguments(launch ResolvedLaunch) []string {
	result := make([]string, 0, len(launch.Entrypoint)+len(launch.Argv))
	result = append(result, launch.Entrypoint...)
	result = append(result, launch.Argv...)
	return result
}

func validatePositiveTopologyFlags(arguments []string, names ...string) error {
	for _, name := range names {
		_, _, _, err := topologyInteger(arguments, name)
		if err != nil {
			return err
		}
	}
	return nil
}

// topologySwitch reads a store_true style switch from arguments: the bare flag
// turns it on, an inline boolean value states it either way and a --no- prefix
// turns it off; the last spelling wins, as it does in the engine's parser. A
// symbolic inline value leaves the state unknown until it is expanded.
func topologySwitch(arguments []string, name string) (on, symbolic bool, err error) {
	negated := "--no-" + strings.TrimPrefix(name, "--")
	for _, argument := range arguments {
		flag, raw, hasValue := strings.Cut(argument, "=")
		switch flag {
		case negated:
			on, symbolic = false, false
		case name:
			if !hasValue {
				on, symbolic = true, false
				continue
			}
			if strings.Contains(raw, "$") {
				on, symbolic = false, true
				continue
			}
			parsed, parseErr := strconv.ParseBool(strings.TrimSpace(raw))
			if parseErr != nil {
				return false, false, topologyFlagErrorf("%s takes no value or a boolean, got %q", name, raw)
			}
			on, symbolic = parsed, false
		}
	}
	return on, symbolic, nil
}

func topologyInteger(arguments []string, names ...string) (int, bool, bool, error) {
	accepted := make(map[string]struct{}, len(names))
	for _, name := range names {
		accepted[name] = struct{}{}
	}
	var value int
	found, symbolic := false, false
	for index := 0; index < len(arguments); index++ {
		name, raw, matched := splitTopologyArgument(arguments[index], accepted)
		if !matched {
			continue
		}
		if raw == "" {
			if index+1 >= len(arguments) {
				return 0, false, false, topologyFlagErrorf("%s requires a value", name)
			}
			index++
			raw = arguments[index]
		}
		if strings.Contains(raw, "$") {
			if found && !symbolic {
				return 0, false, false, topologyFlagErrorf("%s has conflicting concrete and symbolic values", name)
			}
			found, symbolic = true, true
			continue
		}
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			return 0, false, false, topologyFlagErrorf("%s requires a positive integer, got %q", name, raw)
		}
		if found && (symbolic || parsed != value) {
			return 0, false, false, topologyFlagErrorf("%s has conflicting values", name)
		}
		value, found = parsed, true
	}
	return value, found, symbolic, nil
}

func splitTopologyArgument(argument string, accepted map[string]struct{}) (string, string, bool) {
	name, raw, hasEquals := strings.Cut(argument, "=")
	if _, ok := accepted[name]; !ok {
		return "", "", false
	}
	if !hasEquals {
		raw = ""
	}
	return name, raw, true
}

// PlacementDataParallel returns the GPU-multiplying data-parallel degree for
// scheduling. The launch validator remains responsible for engine topology.
func PlacementDataParallel(engine string, quickDP int, templateArgs, userArgs []string) (int, error) {
	dp := quickDP
	if dp < 1 {
		dp = 1
	}
	args := append(append([]string(nil), templateArgs...), userArgs...)
	flags := vllmDataParallelFlags
	if engine == EngineSGLang {
		flags = sglangDataParallelFlags
	}
	value, set, symbolic, err := topologyInteger(args, flags...)
	if err != nil {
		return 0, err
	}
	if symbolic {
		return 0, fmt.Errorf("data parallel degree must be concrete for placement")
	}
	if set {
		dp = value
	}
	return placementDPMultiplier(engine, dp, args)
}

func placementDPMultiplier(engine string, dp int, args []string) (int, error) {
	if engine == EngineSGLang {
		attention, symbolic, err := topologySwitch(args, "--enable-dp-attention")
		if err != nil {
			return 0, err
		}
		if symbolic {
			return 0, fmt.Errorf("DP attention mode must be concrete for placement")
		}
		if attention {
			return 1, nil
		}
	}
	return dp, nil
}

// ExpertParallelAcrossReplicas reports whether the launch spreads a MoE
// model's routed experts over every data-parallel replica: vLLM with
// --enable-expert-parallel (or its -ep alias) sizes the expert-parallel group
// as TP × DP, so each replica holds only its share of the experts while the
// rest of the model stays whole in every replica. Placement sizes the memory a
// card needs from it (estimate.ExpertParallelReplicaWeightBytes). Other engines
// and an unreadable or symbolic switch report false: the conservative
// direction, where every replica is charged the whole model.
func ExpertParallelAcrossReplicas(engine string, templateArgs, userArgs []string) bool {
	if engine != EngineVLLM {
		return false
	}
	args := append(append([]string(nil), templateArgs...), userArgs...)
	on, symbolic, err := topologySwitch(args, "--enable-expert-parallel")
	if err != nil || symbolic {
		return false
	}
	if on {
		return true
	}
	// The short alias carries no value; a later --no-enable-expert-parallel
	// already turned the long form off above, so only an alias after it counts.
	last := -1
	for index, argument := range args {
		switch argument {
		case "-ep":
			last = index
		case "--no-enable-expert-parallel", "--enable-expert-parallel=false":
			last = -1
		}
	}
	return last >= 0
}
