package deploy

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// EnvHostAccess lists the environment keys of ADR 0129 decision 8 that are
// judged like host access, in key order: a vendor's device switch turned on
// (refused unless the platform setting allows host access), and a
// platform-owned key with a value (refused whatever the setting says). A
// switch left at its off value takes nothing, and an empty value states
// nothing: an empty platform-owned key is dropped from the launch
// (dropEmptyPlatformOwnedEnv), because Ascend's runtime fails to create a
// task when ASCEND_VNPU_SPECS is set at all (GWKS-965). The key of an item
// is its name and value, so an edit keeps the same setting and nothing
// else.
func EnvHostAccess(env map[string]string) []HostAccess {
	var items []HostAccess
	for _, name := range sortedEnvKeys(env) {
		declared, ok := accelerator.RuntimeEnvOf(name)
		if !ok {
			continue
		}
		value := strings.TrimSpace(env[name])
		switch declared.Class {
		case accelerator.RuntimeEnvDeviceSwitch:
			if value == "" || strings.EqualFold(value, declared.Off) {
				continue
			}
			items = append(items, HostAccess{EnvKey: name, key: "env:" + name + "=" + value})
		case accelerator.RuntimeEnvPlatformOwned:
			if value == "" {
				continue
			}
			items = append(items, HostAccess{EnvKey: name, Owned: true, key: "env:" + name + "=" + value})
		}
	}
	return items
}

// dropEmptyPlatformOwnedEnv removes each platform-owned key stated with an
// empty value, which states nothing. It is the last step of assembling a
// launch's environment, so neither a template nor a deployment can hand a
// container an empty one (GWKS-965).
func dropEmptyPlatformOwnedEnv(env map[string]string) {
	accelerator.DropEmptyPlatformOwnedEnv(env)
}

// RuntimeEnvWarnings names, in key order, the environment keys of ADR 0129
// decision 8 that are accepted but do not do what they say: a card
// selection key, which the agent makes unread at every start, and a
// runtime option, which chooses among what the node's administrator set up
// for the runtime. Either layer, template or deployment, gets them.
func RuntimeEnvWarnings(env map[string]string) []messages.Warning {
	var warnings []messages.Warning
	for _, name := range sortedEnvKeys(env) {
		declared, ok := accelerator.RuntimeEnvOf(name)
		if !ok {
			continue
		}
		switch declared.Class {
		case accelerator.RuntimeEnvCardSelection:
			warnings = append(warnings, messages.NewWarning(messages.WarningEnvIgnored, map[string]any{"key": name}))
		case accelerator.RuntimeEnvRuntimeOption:
			warnings = append(warnings, messages.NewWarning(messages.WarningEnvVendorRuntimeOption, map[string]any{"key": name}))
		}
	}
	return warnings
}

// DockerArgAnnotationWarnings names each --annotation among docker args
// whose key does not ask for CDI devices (ADR 0129 decision 2): a runtime
// can still read its own annotations, so it is warned about, not refused.
// An annotation that asks for CDI devices is host access
// (DockerArgHostAccess) and named there instead.
func DockerArgAnnotationWarnings(args []string) []messages.Warning {
	var warnings []messages.Warning
	launched := launchedDockerArgs(args)
	for index, arg := range launched {
		if dockerOptionName(arg.option()) != "--annotation" {
			continue
		}
		written := strings.TrimSpace(args[arg.row])
		value, next := launchedOptionValue(launched, index)
		if next && launched[index+1].row != arg.row {
			// The annotation is named with its value, wherever it is written.
			written += " " + value
		}
		if key, _, _ := strings.Cut(value, "="); CDIAnnotationKey(key) {
			continue
		}
		warnings = append(warnings, messages.NewWarning(messages.WarningDockerArgAnnotation, map[string]any{"arg": written}))
	}
	return warnings
}

// PartitionLimitEnvWarnings names each key of env that HAMi-core would read
// for a limit the platform sets on an NVIDIA slice. The agent drops them
// from the launch (accelerator.DGPULimitEnvKey), so a deployment that
// states one is told it is ignored (GWKS-898).
func PartitionLimitEnvWarnings(env map[string]string, computeLimited bool) []messages.Warning {
	var warnings []messages.Warning
	for _, name := range sortedEnvKeys(env) {
		if accelerator.DGPULimitEnvKey(name, computeLimited) {
			warnings = append(warnings, messages.NewWarning(messages.WarningEnvPartitionLimitIgnored, map[string]any{"key": name}))
		}
	}
	return warnings
}

// LaunchLayerWarnings are the warnings one layer's own environment and
// docker args get whoever wrote them (ADR 0129 decisions 2 and 8).
func LaunchLayerWarnings(env map[string]string, dockerArgs []string) []messages.Warning {
	return append(RuntimeEnvWarnings(env), DockerArgAnnotationWarnings(dockerArgs)...)
}

func sortedEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
