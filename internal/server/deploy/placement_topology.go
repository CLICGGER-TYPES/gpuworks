package deploy

import (
	enginenames "gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
)

// LaunchPlacementTopology reads the effective degrees from the merged
// command. A guarded profile requires inspectable engine arguments.
func LaunchPlacementTopology(engine string, launch ResolvedLaunch, nodes int) (parallelism.Spec, error) {
	out := parallelism.Spec{NNodes: nodes, TP: 1, PP: 1, DP: 1}
	if engine != EngineVLLM && engine != EngineSGLang {
		return out, messages.NewProductError(messages.ErrorLaunchTopologyUnverifiable, "cannot verify launch topology", map[string]any{"engine": engine, "reason": "unsupported_engine"})
	}
	if launch.CommandMode == string(CommandManual) {
		return out, messages.NewProductError(messages.ErrorLaunchTopologyUnverifiable, "cannot verify launch topology", map[string]any{"engine": engine, "reason": "manual_command"})
	}
	arguments := launchArguments(launch)
	for _, dimension := range []struct {
		flags  []string
		degree *int
	}{
		{TPFlagsForEngine(engine), &out.TP},
		{enginenames.PipelineFlags(engine), &out.PP},
		{enginenames.DataParallelFlags(engine), &out.DP},
		{[]string{"--nnodes"}, &out.NNodes},
	} {
		value, set, symbolic, err := topologyInteger(arguments, dimension.flags...)
		if err != nil {
			return out, err
		}
		if symbolic {
			return out, messages.NewProductError(messages.ErrorLaunchTopologyUnverifiable, "cannot verify launch topology", map[string]any{"engine": engine, "reason": "symbolic_argument"})
		}
		if set {
			*dimension.degree = value
		}
	}
	dp, err := placementDPMultiplier(engine, out.DP, arguments)
	if err != nil {
		return out, messages.NewProductError(messages.ErrorLaunchTopologyUnverifiable, err.Error(), map[string]any{"engine": engine, "reason": "symbolic_argument"})
	}
	out.DP = dp
	return out.Normalized(), nil
}
