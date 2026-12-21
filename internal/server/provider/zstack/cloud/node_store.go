package cloud

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/provider/zstack/cloud/resourceclaim"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// NewNodeStore adapts *store.Store to resourceclaim.NodeStore.
func NewNodeStore(st *store.Store) resourceclaim.NodeStore {
	if st == nil {
		return nil
	}
	return storeNodeAdapter{st: st}
}

type storeNodeAdapter struct {
	st *store.Store
}

func (a storeNodeAdapter) NodeByUUID(uuid string) (resourceclaim.Node, error) {
	n, err := a.st.NodeByUUID(uuid)
	if errors.Is(err, store.ErrNotFound) {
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
	n, err := a.st.NodeWithGPUs(uuid)
	if errors.Is(err, store.ErrNotFound) {
		return resourceclaim.Node{}, resourceclaim.ErrNotFound
	}
	if err != nil {
		return resourceclaim.Node{}, err
	}
	owned := n.OwnedGPUs()
	gpus := make([]resourceclaim.GPU, len(owned))
	for i, g := range owned {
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
	_, err := a.st.InstanceByUUID(uuid)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
