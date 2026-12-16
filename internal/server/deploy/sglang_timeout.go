package deploy

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

func (sglangEngine) StartupTimeouts() []StartupTimeout {
	return []StartupTimeout{{Flag: "--dist-timeout", NativeSeconds: sglangDistTimeoutSeconds}}
}

// SGLang's LLM server accepts --dist-timeout in seconds across the catalog
// releases starting at v0.5.12 (sglang/srt/server_args.py). When unset it
// delegates to the device's PyTorch process group.
func sglangDistTimeoutSeconds(launch LaunchShape, vendor string) int {
	if len(launch.Entrypoint) == 0 || sglangLaunchServer(launch) != sglangServerLLM ||
		compareVersion(launch.EngineVersion, "0.5.12") < 0 {
		return 0
	}
	args := slices.Concat(launch.Entrypoint, launch.Args)
	flags := flagSet(args)
	// A config file may already set the timeout. A different device or
	// elastic backend may use a different process group implementation.
	if flags["--config"] || flags["--dist_timeout"] || flags["--elastic-ep-backend"] {
		return 0
	}
	if device, set := lastFlagValue(args, "--device"); set && device != "cuda" {
		return 0
	}
	// Independent DP replicas each have their own TP × PP group.
	tp, _, tpSymbolic, tpErr := topologyInteger(args, sglangTensorParallelFlags...)
	pp, _, ppSymbolic, ppErr := topologyInteger(args, sglangPipelineParallelFlags...)
	if tpErr != nil || ppErr != nil || tpSymbolic || ppSymbolic || (tp <= 1 && pp <= 1) {
		return 0
	}
	return accelerator.TorchGroupTimeoutSeconds(vendor)
}
