package planning

import (
	"context"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// modelDiskNeed returns only the bytes that still have to arrive on the
// selected node. A complete local artifact consumes no new capacity, while a
// partial transfer reserves its remaining bytes. Missing or unusable state is
// treated conservatively as a full download.
func modelDiskNeed(st modelFileAtReader, model *store.Model, node *store.Node, storageID uint, totalBytes int64) int64 {
	if totalBytes <= 0 || isNilReader(st) || model == nil || node == nil || model.ID == 0 || node.ID == 0 {
		return max(totalBytes, 0)
	}
	mf, err := st.ModelFileAt(store.FileRef{ModelID: model.ID, StorageID: storageID, NodeID: node.ID})
	if err != nil {
		return totalBytes
	}
	switch mf.State {
	case proto.MFPresent, proto.MFRegistered:
		return 0
	case proto.MFDownloading, proto.MFSyncing:
		if mf.Downloaded >= totalBytes {
			return 0
		}
		if mf.Downloaded > 0 {
			return totalBytes - mf.Downloaded
		}
	}
	return totalBytes
}

func componentDiskNeed(st modelFileAtReader, node *store.Node, storageID uint, fallbackBytes int64, artifacts []Artifact) int64 {
	if len(artifacts) == 0 {
		return max(fallbackBytes, 0)
	}
	var needed int64
	for _, artifact := range artifacts {
		needed += modelDiskNeed(st, &store.Model{ID: artifact.ModelID}, node, storageID, artifact.StorageBytes)
	}
	return needed
}

// Resolve the same group and selection mode as admission. For a refusal
// before group selection, fall back to the requested cards or the whole node.
func refusedPlacementContract(resolver string, node *store.Node, indexes []int, automatic bool, parallel parallelism.Spec) int64 {
	if strings.TrimSpace(resolver) == "" || node == nil {
		return 0
	}
	if len(indexes) == 0 {
		for _, gpu := range node.OwnedGPUs() {
			indexes = append(indexes, gpu.Index)
		}
	}
	if len(indexes) == 0 {
		return 0
	}
	resolved, err := placement.Resolve(context.Background(), resolver, placementGPU(node, indexes, automatic, parallel))
	if err != nil || resolved.Reason != "" {
		return 0
	}
	return resolved.GPUMemoryMiBPerDevice << 20
}

// placementGPU is the resolver's input for the cards one node gives the
// instance. Every rank of a multi-node group resolves on its own node's cards,
// with the requested global parallelism degrees beside the local card count.
func placementGPU(node *store.Node, indexes []int, automatic bool, parallel parallelism.Spec) placement.GPU {
	parallel = parallel.Normalized()
	input := placement.GPU{
		Count: len(indexes), Indexes: append([]int(nil), indexes...), Automatic: automatic,
		NNodes: parallel.NNodes, TensorParallel: parallel.TP,
		PipelineParallel: parallel.PP, DataParallel: parallel.DP,
	}
	selected := make(map[int]struct{}, len(indexes))
	for _, index := range indexes {
		selected[index] = struct{}{}
	}
	for _, gpu := range node.OwnedGPUs() {
		if _, ok := selected[gpu.Index]; !ok {
			continue
		}
		if input.Vendor == "" {
			input.Vendor = strings.ToLower(strings.TrimSpace(gpu.Vendor))
		}
		input.Names = append(input.Names, gpu.Name)
		memory := float64(gpu.MemoryTotal) / (1 << 30)
		input.MemoriesGiB = append(input.MemoriesGiB, memory)
		if input.MinMemoryGiB == 0 || (memory > 0 && memory < input.MinMemoryGiB) {
			input.MinMemoryGiB = memory
		}
	}
	return input
}

func selectedGPUCapacity(node *store.Node, indexes []int) int64 {
	if node == nil {
		return 0
	}
	selected := map[int]bool{}
	for _, index := range indexes {
		selected[index] = true
	}
	var capacity int64
	for _, gpu := range node.OwnedGPUs() {
		// The scheduler's pick is the verdict: a card it chose for a
		// partition may be one shared with processes outside the platform,
		// which takes no whole-card work.
		if (len(selected) > 0 && !selected[gpu.Index]) || (len(selected) == 0 && !node.CardTakesWork(gpu)) {
			continue
		}
		if len(selected) > 0 {
			if capacity == 0 || gpu.MemoryTotal < capacity {
				capacity = gpu.MemoryTotal
			}
		} else if gpu.MemoryTotal > capacity {
			capacity = gpu.MemoryTotal
		}
	}
	return capacity
}

// LoadConfig parses the modelconfig stored in a model's Meta (config.json).
func LoadConfig(m *store.Model) *modelconfig.Config {
	if m == nil || m.Meta == "" {
		return nil
	}
	cfg, err := modelconfig.Parse(strings.NewReader(m.Meta))
	if err != nil {
		return nil
	}
	return cfg
}

func nodeGPUProfile(node *store.Node) (string, string, string, float64) {
	owned := node.OwnedGPUs()
	if len(owned) == 0 {
		return "", "", "", 0
	}
	g := owned[0]
	for _, gpu := range owned {
		if node.CardTakesWork(gpu) {
			g = gpu
			break
		}
	}
	arch := node.ArchOf(g)
	return node.VendorOf(g), arch.ID, arch.Family, parseCC(g.ComputeCapability)
}

// deploymentFeatures are the platform features a deployment asks of the nodes
// it runs on, beyond its engine and accelerator (accelerator.Feature).
func deploymentFeatures(in Input) []accelerator.Feature {
	if in.TargetRequests != nil {
		return nil
	} // Every retained card was checked with its own resolved facts.
	return requestedInputFeaturesForVendor(in, "")
}
