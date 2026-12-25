package cloud

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/provider/zstack/cloud/resourceclaim"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// NewNodeStore adapts the driver's store to resourceclaim.NodeStore; nil for
// none.
func NewNodeStore(ds cloudstore.DriverStore) resourceclaim.NodeStore {
	if ds == nil {
		return nil
	}
	return storeNodeAdapter{st: ds}
}

type storeNodeAdapter struct {
	st cloudstore.DriverStore
}

func (a storeNodeAdapter) NodeByUUID(uuid string) (resourceclaim.Node, error) {
	n, err := a.st.NodeByUUID(uuid)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return resourceclaim.Node{}, resourceclaim.ErrNotFound
	}
	if err != nil {
		return resourceclaim.Node{}, err
	}
	return resourceclaim.Node{
		UUID:       n.UUID,
		State:      n.State,
		ServerURL:  n.ServerURL,
		GPUCount:   n.GPUCount,
		MemTotalKB: n.MemTotalKB,
	}, nil
}

func (a storeNodeAdapter) NodeWithGPUs(uuid string) (resourceclaim.Node, error) {
	n, err := a.st.NodeWithOwnedGPUs(uuid)
	if errors.Is(err, cloudstore.ErrNotFound) {
		return resourceclaim.Node{}, resourceclaim.ErrNotFound
	}
	if err != nil {
		return resourceclaim.Node{}, err
	}
	gpus := make([]resourceclaim.GPU, len(n.OwnedGPUs))
	for i, g := range n.OwnedGPUs {
		gpus[i] = resourceclaim.GPU{Index: g.Index, PCIeBDF: g.PCIeBDF}
	}
	return resourceclaim.Node{
		UUID:       n.UUID,
		State:      n.State,
		ServerURL:  n.ServerURL,
		GPUCount:   n.GPUCount,
		MemTotalKB: n.MemTotalKB,
		GPUs:       gpus,
	}, nil
}

func (a storeNodeAdapter) InstanceExists(uuid string) (bool, error) {
	return a.st.InstanceExists(uuid)
}
