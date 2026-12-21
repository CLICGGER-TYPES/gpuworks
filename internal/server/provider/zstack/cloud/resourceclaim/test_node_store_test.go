package resourceclaim

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/store"
)

type testNodeStore struct {
	st *store.Store
}

func (a testNodeStore) NodeByUUID(uuid string) (Node, error) {
	n, err := a.st.NodeByUUID(uuid)
	if errors.Is(err, store.ErrNotFound) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, err
	}
	return Node{UUID: n.UUID, State: n.State, ServerURL: n.ServerURL, GPUCount: n.GPUCount, MemTotalKB: n.MemTotalKB}, nil
}

func (a testNodeStore) NodeWithGPUs(uuid string) (Node, error) {
	n, err := a.st.NodeWithGPUs(uuid)
	if errors.Is(err, store.ErrNotFound) {
		return Node{}, ErrNotFound
	}
	if err != nil {
		return Node{}, err
	}
	gpus := make([]GPU, len(n.GPUs))
	for i, g := range n.GPUs {
		gpus[i] = GPU{Index: g.Index, PCIeBDF: g.PCIeBDF}
	}
	return Node{UUID: n.UUID, State: n.State, ServerURL: n.ServerURL, GPUCount: n.GPUCount, MemTotalKB: n.MemTotalKB, GPUs: gpus}, nil
}

func (a testNodeStore) InstanceExists(uuid string) (bool, error) {
	_, err := a.st.InstanceByUUID(uuid)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
