package deploy

import (
	"fmt"
	"math"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Container CPU and memory limits (ADR 0121). Each resource is resolved on
// its own, from the first layer that states it: the deployment, the template
// spec, the site default per card, and otherwise none.

// ResourceNoLimit at a layer is an explicit "no limit": it stops the layers
// below. Zero states nothing and inherits.
const ResourceNoLimit int64 = -1

// ResourceLayer is what one layer (a deployment, a template spec) states.
type ResourceLayer struct {
	CPUMillis   int64
	MemoryBytes int64
}

// SiteResourceDefault is the site's default per card; zero states none.
type SiteResourceDefault struct {
	CPUPerCardMillis   int64
	MemoryPerCardBytes int64
}

// ValidateResourceLayer refuses a layer value that is neither 0, -1 nor a
// positive amount.
func ValidateResourceLayer(layer ResourceLayer) error {
	for _, field := range []struct {
		name  string
		value int64
	}{{"cpu_millis", layer.CPUMillis}, {"memory_bytes", layer.MemoryBytes}} {
		if field.value < ResourceNoLimit {
			return messages.NewProductError(messages.ErrorContainerLimitInvalid,
				fmt.Sprintf("%s %d is not a limit: use 0 to inherit, -1 for no limit, or a positive amount", field.name, field.value),
				map[string]any{"resource": field.name, "value": field.value})
		}
	}
	return nil
}

// ResolveContainerResources resolves a launch's limits for an instance with
// cards cards. A site default is per card, and an instance with no card
// counts as one: the default sizes host-side processes, which do not shrink
// with the cards. Nil when neither resource has a limit.
func ResolveContainerResources(deployment, template ResourceLayer, site SiteResourceDefault, cards int) *proto.ContainerResources {
	cards = max(cards, 1)
	out := &proto.ContainerResources{}
	out.CPUMillis, out.CPUSource = resolveResource(deployment.CPUMillis, template.CPUMillis, site.CPUPerCardMillis, cards)
	out.MemoryBytes, out.MemorySource = resolveResource(deployment.MemoryBytes, template.MemoryBytes, site.MemoryPerCardBytes, cards)
	if !out.Limited() {
		return nil
	}
	return out
}

func resolveResource(deployment, template, perCard int64, cards int) (int64, string) {
	for _, layer := range []struct {
		value  int64
		source string
	}{{deployment, proto.ContainerResourceSourceDeployment}, {template, proto.ContainerResourceSourceTemplate}} {
		switch {
		case layer.value == ResourceNoLimit:
			return 0, layer.source
		case layer.value > 0:
			return layer.value, layer.source
		}
	}
	if perCard > 0 {
		if perCard > math.MaxInt64/int64(cards) {
			return math.MaxInt64, proto.ContainerResourceSourceSiteDefault
		}
		return perCard * int64(cards), proto.ContainerResourceSourceSiteDefault
	}
	return 0, proto.ContainerResourceSourceNone
}

// ResourceNeed is what a launch is known to need of its container's limits.
type ResourceNeed struct {
	// KVCPUTierBytes and CPUOffloadBytes are written in full by the engine,
	// and charged to the container's memory cgroup: the tier as /dev/shm
	// tmpfs pages (also under --ipc=host, where they are the host's /dev/shm
	// pages the container's processes write), the offload as anonymous memory.
	KVCPUTierBytes  int64
	CPUOffloadBytes int64
	// ShmBytes is the resolved /dev/shm size, which already holds the tier;
	// what it holds beyond the tier is headroom charged only as written.
	ShmBytes int64
	// HostOverheadBytes is the engine process's own host memory.
	HostOverheadBytes int64
	// EngineCores is EngineCoreNeed.
	EngineCores int
}

// ContainerResourceChecks refuses a memory limit below what the engine writes
// in full, and warns when the memory limit leaves no room for the /dev/shm
// headroom and the process, or the CPU limit is under the engine's core need.
func ContainerResourceChecks(r *proto.ContainerResources, need ResourceNeed) ([]messages.Warning, error) {
	if !r.Limited() {
		return nil, nil
	}
	var warnings []messages.Warning
	if r.MemoryBytes > 0 {
		floor := saturatingSum(need.KVCPUTierBytes, need.CPUOffloadBytes)
		if r.MemoryBytes < floor {
			return nil, messages.NewProductError(messages.ErrorContainerMemoryLimitBelowLaunchNeed,
				fmt.Sprintf("the memory limit %g GiB is below the %g GiB the engine writes in full (CPU KV tier %g GiB, CPU offload %g GiB), so the container would be killed while it loads; raise the limit", gibRoundedDown(r.MemoryBytes), gibRoundedUp(floor), gibRoundedUp(need.KVCPUTierBytes), gibRoundedUp(need.CPUOffloadBytes)),
				map[string]any{"limit_gib": gibRoundedDown(r.MemoryBytes), "need_gib": gibRoundedUp(floor), "tier_gib": gibRoundedUp(need.KVCPUTierBytes), "offload_gib": gibRoundedUp(need.CPUOffloadBytes)})
		}
		headroom := max(need.ShmBytes-need.KVCPUTierBytes, 0)
		if want := saturatingSum(floor, headroom, need.HostOverheadBytes); r.MemoryBytes < want {
			warnings = append(warnings, messages.NewWarning(messages.WarningContainerMemoryLimitTight,
				map[string]any{"limit_gib": gibRoundedDown(r.MemoryBytes), "want_gib": gibRoundedUp(want)}))
		}
	}
	if r.CPUMillis > 0 && need.EngineCores > 0 && r.CPUMillis < int64(need.EngineCores)*1000 {
		warnings = append(warnings, messages.NewWarning(messages.WarningContainerCPULimitBelowEngineNeed,
			map[string]any{"limit_cores": float64(r.CPUMillis) / 1000, "required_cores": need.EngineCores}))
	}
	return warnings, nil
}

// EngineCoreNeed is the cores the API servers, DP ranks and GPU workers of a
// launch need: one each, plus one more with DP. W10 and the CPU limit
// warning both read it.
func EngineCoreNeed(q LaunchConfig, gpuCount int) int {
	need := q.APIServerCount + q.DP + gpuCount
	if q.DP > 1 {
		need++
	}
	return need
}

func saturatingSum(values ...int64) int64 {
	var sum int64
	for _, v := range values {
		if v > math.MaxInt64-sum {
			return math.MaxInt64
		}
		sum += v
	}
	return sum
}
