package deploy

import (
	"slices"
	"strconv"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

const (
	sglangDistTimeoutFlag = "--dist-timeout"
	sglangWatchdogFlag    = "--watchdog-timeout"
	// sglang/srt/arg_groups/fields/device.py (v0.5.23) and server_args.py
	// (v0.5.12). The hard watchdog monitors forward progress during serving.
	sglangWatchdogSeconds = 300
)

// The release is known at materialization. Replaying an existing allocation
// must work without the image catalog, even for an unversioned tag.
func (sglangEngine) StartupTimeoutFlags(version string) []string {
	if compareVersion(version, "0.5.12") < 0 {
		return nil
	}
	return []string{sglangDistTimeoutFlag, sglangWatchdogFlag}
}

func (sglangEngine) ApplyStartupBudget(launch *ResolvedLaunch, p Params) {
	if len(p.Quick.AutoTimeoutFlags) == 0 || len(launch.Entrypoint) == 0 ||
		sglangLaunchServer(LaunchShape{Entrypoint: launch.Entrypoint, Args: launch.Argv}) != sglangServerLLM {
		return
	}
	distSeconds := accelerator.TorchGroupTimeoutSeconds(p.Vendor)
	if distSeconds == 0 {
		return
	}
	args := normalizedFlags(launchArguments(*launch))
	flags := flagSet(args)
	// A config file can set either wait. A different device or elastic
	// backend may use another process group implementation.
	if flags["--"] || flags["--config"] || flags["--elastic-ep-backend"] {
		return
	}
	if device, set := lastFlagValue(args, "--device"); set && device != "cuda" {
		return
	}
	// Independent DP replicas each have their own TP × PP group.
	tp, _, tpSymbolic, tpErr := topologyInteger(args, sglangTensorParallelFlags...)
	pp, _, ppSymbolic, ppErr := topologyInteger(args, sglangPipelineParallelFlags...)
	if tpErr != nil || ppErr != nil || tpSymbolic || ppSymbolic || (tp <= 1 && pp <= 1) {
		return
	}
	// The Python adapter normally puts all arguments in Entrypoint.
	// A template can replace the executable and leave a separate argv.
	target := &launch.Entrypoint
	if len(launch.Argv) > 0 {
		target = &launch.Argv
	}
	add := func(flag string, native int) {
		if !slices.Contains(p.Quick.AutoTimeoutFlags, flag) || flags[flag] {
			return
		}
		if seconds, ok := extendedTimeoutSeconds(launch.StartTimeoutSeconds, native); ok {
			*target = append(*target, flag, strconv.Itoa(seconds))
		}
	}
	add(sglangDistTimeoutFlag, distSeconds)
	add(sglangWatchdogFlag, sglangWatchdogSeconds)
}
