package deploy

import (
	"slices"
	"strconv"
)

// AutoTimeoutFlagsKey is persisted with the launch and never set by clients.
const AutoTimeoutFlagsKey = "_auto_timeout_flags"

// StartupTimeout describes an engine flag in seconds. NativeSeconds returns
// the engine's default on this launch, or zero if unknown or inapplicable.
type StartupTimeout struct {
	Flag          string
	NativeSeconds func(LaunchShape, string) int
}

// applyStartupTimeouts implements max(platform budget, native default) for
// each eligible flag. Leave the default implicit when it wins. The platform
// deadline remains independent and still bounds the entire startup.
func applyStartupTimeouts(launch *ResolvedLaunch, input ResolveLaunchInput) {
	p := input.Params
	shape := LaunchShape{
		Entrypoint: launch.Entrypoint, Args: launch.Argv,
		EngineVersion: ImageEngineVersion(input.Engine.Name(), input.Image, p.ImageCapabilities.EngineVersion),
	}
	flags := flagSet(launchArguments(*launch))
	if flags["--"] {
		return
	}
	for _, timeout := range hooks(input.Engine).StartupTimeouts() {
		if flags[timeout.Flag] || !slices.Contains(p.Quick.AutoTimeoutFlags, timeout.Flag) {
			continue
		}
		native := timeout.NativeSeconds(shape, p.Vendor)
		if native <= 0 || launch.StartTimeoutSeconds <= native {
			continue
		}
		// The adapter may put the entire command in Entrypoint or split
		// the executable from the arguments when a template replaces it.
		args := &launch.Argv
		if len(*args) == 0 {
			args = &launch.Entrypoint
		}
		*args = append(*args, timeout.Flag, strconv.Itoa(launch.StartTimeoutSeconds))
	}
}
