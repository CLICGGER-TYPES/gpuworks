package accelerator

import "strings"

// RuntimeEnvClass is how the platform treats an environment key a vendor's
// container runtime or runtime library reads (ADR 0129 decision 8).
type RuntimeEnvClass int

const (
	// RuntimeEnvCardSelection keys pick the cards a container gets. Which
	// cards a workload gets is the scheduler's alone: the agent makes the
	// workload's own value unread at every start, and the server only warns
	// that it is ignored.
	RuntimeEnvCardSelection RuntimeEnvClass = iota + 1
	// RuntimeEnvDeviceSwitch keys hand host devices beyond the cards to the
	// container. A deployment may state them only where the platform
	// administrator allows host access; without one in the launch, the
	// agent writes Off over the image's own, and leaves the image's own
	// value standing when the key has no safe Off.
	RuntimeEnvDeviceSwitch
	// RuntimeEnvPlatformOwned keys change host state or what the runtime
	// mounts. A deployment may not state them at all; without one in the
	// launch, the agent writes Off over the image's own, and leaves the
	// image's own value standing when the key has no safe Off.
	RuntimeEnvPlatformOwned
	// RuntimeEnvRuntimeOption keys choose among what the node's administrator
	// set up for the runtime. They are accepted and warned about.
	RuntimeEnvRuntimeOption
)

// RuntimeEnv is one environment key, or every key with a prefix, that a
// vendor's runtime reads.
type RuntimeEnv struct {
	// Key is the variable's name, or its prefix when Prefix is set.
	Key    string
	Prefix bool
	Class  RuntimeEnvClass
	// Off is the value the agent writes for a device switch or a
	// platform-owned key the launch does not state, over the image's own.
	// It is empty when there is nothing safe to write: Ascend's
	// ascend-docker-runtime fails to create the task when
	// ASCEND_VNPU_SPECS is set at all beside ASCEND_VISIBLE_DEVICES, an
	// empty value included (GWKS-965), so its platform-owned keys are left
	// alone instead.
	Off string
}

// Matches reports whether the environment key name is this one.
func (e RuntimeEnv) Matches(name string) bool {
	if e.Prefix {
		return strings.HasPrefix(name, e.Key) && len(name) > len(e.Key)
	}
	return name == e.Key
}

// RuntimeEnvOf answers how the platform treats the environment key name,
// over every vendor's runtime: the server judges a deployment before it is
// placed, so it cannot ask which vendor's runtime will read the key.
func RuntimeEnvOf(name string) (RuntimeEnv, bool) {
	for _, spec := range vendorSpecs {
		for _, env := range spec.runtimeEnv {
			if env.Matches(name) {
				return env, true
			}
		}
	}
	return RuntimeEnv{}, false
}

// DropEmptyPlatformOwnedEnv removes each platform-owned key stated with an
// empty value, which states nothing. Ascend's runtime fails to create a task
// when ASCEND_VNPU_SPECS is set at all beside ASCEND_VISIBLE_DEVICES, an empty
// value included (GWKS-965), so assembled launches and the agent's effective
// launch copy apply this same rule from the vendor declarations.
func DropEmptyPlatformOwnedEnv(env map[string]string) {
	for name, value := range env {
		if strings.TrimSpace(value) != "" {
			continue
		}
		if declared, ok := RuntimeEnvOf(name); ok && declared.Class == RuntimeEnvPlatformOwned {
			delete(env, name)
		}
	}
}

// VendorRuntimeEnv lists the environment keys the vendor's runtime reads.
func VendorRuntimeEnv(vendor string) []RuntimeEnv {
	spec, ok := vendorSpecOf(vendor)
	if !ok {
		return nil
	}
	return append([]RuntimeEnv(nil), spec.runtimeEnv...)
}
