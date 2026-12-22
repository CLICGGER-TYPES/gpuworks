package planning

import (
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/sleep"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// HostMemory reads a node's host memory as last observed: what is available
// now and the total. ok is false when there is no recent observation.
type HostMemory func(nodeUUID string) (availableBytes, totalBytes int64, ok bool)

// SnapshotHostMemory reads a node at most once during a single decision,
// including when it has no recent sample.
func SnapshotHostMemory(host HostMemory) HostMemory {
	if host == nil {
		return nil
	}
	type sample struct {
		available, total int64
		ok               bool
	}
	samples := map[string]sample{}
	return func(node string) (int64, int64, bool) {
		point, found := samples[node]
		if !found {
			point.available, point.total, point.ok = host(node)
			samples[node] = point
		}
		return point.available, point.total, point.ok
	}
}

// HostMemoryFromMetrics reads a node's host memory from the host series its
// agent reports: latest answers a node's newest recent sample of a metric.
// Available is the total less what is in use.
func HostMemoryFromMetrics(latest func(metric, nodeUUID string) (float64, bool)) HostMemory {
	return func(nodeUUID string) (int64, int64, bool) {
		total, okTotal := latest("gpuworks_node_mem_total_bytes", nodeUUID)
		used, okUsed := latest("gpuworks_node_mem_used_bytes", nodeUUID)
		if !okTotal || !okUsed || total <= 0 {
			return 0, 0, false
		}
		return int64(total - used), int64(total), true
	}
}

// hostMemoryWindow is how recent a host memory sample must be to count: a
// node that reported nothing since is not known.
const hostMemoryWindow = 2 * time.Minute

// RecentHostMemory reads a node's host memory from the samples its agent
// reported within hostMemoryWindow of now: latest answers a node's newest
// sample of a metric since sinceMS. Nil latest knows nothing.
func RecentHostMemory(latest func(metric, nodeUUID string, sinceMS int64) (float64, bool), now func() time.Time) HostMemory {
	if latest == nil {
		return nil
	}
	return func(nodeUUID string) (int64, int64, bool) {
		since := now().Add(-hostMemoryWindow).UnixMilli()
		return HostMemoryFromMetrics(func(metric, node string) (float64, bool) {
			return latest(metric, node, since)
		})(nodeUUID)
	}
}

// L1HostMemoryRefusal is why an L1 sleep of the named instances may not
// proceed, nil when it may: on some node, the weights the awake instances
// there would move into host memory exceed what the host has available less
// its headroom (sleep.HostMemoryHeadroom). An instance whose engine already
// holds the host buffer of an earlier L1 sleep moves nothing new and is not
// counted. An instance's weights are the ones its launch was resolved with
// (LaunchWeightBytes), the figure the memory limit check uses too; the model's
// stand in for an instance with no record of them, and an instance whose
// weights are unknown is not counted. Each rank of a multi-node replica moves
// its own share of the weights onto its own host. A node with no recent host
// memory observation is not refused: the platform does not know, and the
// operator still decides.
func L1HostMemoryRefusal(st SleepLevelReader, dep *store.Deployment, named []store.Instance, host HostMemory) *SleepRefusal {
	if host == nil || len(named) == 0 {
		return nil
	}
	need, order := l1HostMemoryNeeds(st, dep, named)
	for _, id := range order {
		node, err := st.NodeByID(id)
		if err != nil {
			continue
		}
		available, total, ok := host(node.UUID)
		if !ok {
			continue
		}
		if need[id] > available-sleep.HostMemoryHeadroom(total) {
			return &SleepRefusal{Code: sleep.CodeHostMemoryInsufficient, Params: map[string]any{
				"node":          node.DisplayName(),
				"need_gib":      fmt.Sprintf("%.1f", float64(need[id])/(1<<30)),
				"available_gib": fmt.Sprintf("%.1f", float64(available)/(1<<30)),
			}}
		}
	}
	return nil
}

// l1HostMemoryNeeds reads the additional host memory an L1 order would take,
// in the order of first use of each node.
func l1HostMemoryNeeds(st SleepLevelReader, dep *store.Deployment, named []store.Instance) (map[uint]int64, []uint) {
	var modelWeightBytes int64
	if model, err := st.GetModel(dep.ModelID); err == nil {
		modelWeightBytes = model.WeightBytes
	}
	need := map[uint]int64{}
	var order []uint
	for i := range named {
		in := &named[i]
		// An engine that already slept at L1 keeps that host memory pinned
		// (store.Instance.L1HostBufferHeld): the node's available memory
		// already excludes it, and counting it again refuses a sleep that
		// takes nothing new.
		if in.SleepLevel > 0 || !proto.InstanceFillsReplica(in.State) || in.L1HostBufferHeld {
			continue
		}
		share := LaunchWeightBytes(in, modelWeightBytes) / int64(max(in.NNodes, 1))
		if share <= 0 {
			continue
		}
		if _, seen := need[in.NodeID]; !seen {
			order = append(order, in.NodeID)
		}
		need[in.NodeID] += share
	}
	return need, order
}

// SleepHostBackingRefusal is why a sleepable engine taking poolBytes of GPU
// memory may not start on node, nil when it may: the node's accelerator keeps
// host memory behind that GPU memory (accelerator.SleepPoolOnHostMemory) and
// the host has less available than the engine needs (sleep.HostBackingNeed).
// Started anyway, the kernel kills the engine while it allocates. A node with
// no recent host memory observation is not refused, as for an L1 sleep.
func SleepHostBackingRefusal(node *store.Node, poolBytes int64, host HostMemory) error {
	if host == nil || node == nil || poolBytes <= 0 || !accelerator.SleepPoolOnHostMemory(node.GPUVendor) {
		return nil
	}
	available, total, ok := host(node.UUID)
	if !ok {
		return nil
	}
	need, fits := sleep.HostBackingNeed(poolBytes, available, total)
	if fits {
		return nil
	}
	code := sleep.CodeHostBackingInsufficient
	return messages.NewProductError(code, messages.SleepRefusalFallback(code), map[string]any{
		"node":          node.DisplayName(),
		"vendor":        accelerator.VendorBrand(node.GPUVendor),
		"need_gib":      fmt.Sprintf("%.1f", float64(need)/(1<<30)),
		"available_gib": fmt.Sprintf("%.1f", float64(available)/(1<<30)),
	})
}
