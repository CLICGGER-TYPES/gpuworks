package planning

import (
	"gpuworks.ai/gpuworks/internal/server/partitioncap"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PartitionNode projects a store.Node onto the pure value facts partitioncap
// consumes, preserving OwnedGPUs filtering.
func PartitionNode(node *store.Node) *partitioncap.Node {
	if node == nil {
		return nil
	}
	owned := node.OwnedGPUs()
	gpus := make([]partitioncap.GPU, len(owned))
	for i, g := range owned {
		gpus[i] = partitioncap.GPU{
			Index:  g.Index,
			Vendor: g.Vendor,
			ArchID: g.ArchID,
		}
	}
	return &partitioncap.Node{
		Name:                    node.Name,
		UUID:                    node.UUID,
		GPUVendor:               node.GPUVendor,
		Arch:                    node.Arch,
		Framework:               node.Framework,
		FrameworkVersion:        node.FrameworkVersion,
		RuntimeDriver:           node.RuntimeDriver,
		PartitionAssets:         node.PartitionAssets,
		PartitionProbes:         node.PartitionProbes,
		PartitionSafetyProtocol: node.PartitionSafetyProtocol,
		OwnedGPUs:               gpus,
	}
}

// PartitionGPU projects one store.GPU onto the pure value facts partitioncap
// consumes.
func PartitionGPU(gpu *store.GPU) *partitioncap.GPU {
	if gpu == nil {
		return nil
	}
	return &partitioncap.GPU{
		Index:  gpu.Index,
		Vendor: gpu.Vendor,
		ArchID: gpu.ArchID,
	}
}
