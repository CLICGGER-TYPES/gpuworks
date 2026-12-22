package store

import (
	"errors"

	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// CloudLedger is the ZStack Cloud provider's ledger (its cloud hosts and
// resource leases, the tables of migrations 135 and 136) over this store's
// database. It is how the provider reaches those tables: the raw handle DB()
// returns is for tests, not for other packages.
func (s *Store) CloudLedger() *cloudstore.Store {
	if s == nil {
		return nil
	}
	return cloudstore.New(s.db)
}

// CloudDriverRepo adapts *Store to cloudstore.DriverStore so
// internal/server/provider/zstack/cloud never imports internal/server/store.
func (s *Store) CloudDriverRepo() cloudstore.DriverStore {
	if s == nil {
		return nil
	}
	return &cloudDriverRepo{st: s}
}

type cloudDriverRepo struct {
	st *Store
}

func (r *cloudDriverRepo) CloudLedger() *cloudstore.Store {
	return r.st.CloudLedger()
}

func (r *cloudDriverRepo) NodeByUUID(uuid string) (cloudstore.Node, error) {
	n, err := r.st.NodeByUUID(uuid)
	if errors.Is(err, ErrNotFound) {
		return cloudstore.Node{}, cloudstore.ErrNotFound
	}
	if err != nil {
		return cloudstore.Node{}, err
	}
	return cloudstore.Node{
		ID:         n.ID,
		UUID:       n.UUID,
		State:      n.State,
		ServerURL:  n.ServerURL,
		GPUCount:   n.GPUCount,
		MemTotalKB: n.MemTotalKB,
	}, nil
}

func (r *cloudDriverRepo) NodeWithOwnedGPUs(uuid string) (cloudstore.Node, error) {
	n, err := r.st.NodeWithGPUs(uuid)
	if errors.Is(err, ErrNotFound) {
		return cloudstore.Node{}, cloudstore.ErrNotFound
	}
	if err != nil {
		return cloudstore.Node{}, err
	}
	owned := n.OwnedGPUs()
	gpus := make([]cloudstore.GPU, len(owned))
	for i, g := range owned {
		gpus[i] = cloudstore.GPU{Index: g.Index, PCIeBDF: g.PCIeBDF}
	}
	return cloudstore.Node{
		ID:         n.ID,
		UUID:       n.UUID,
		State:      n.State,
		ServerURL:  n.ServerURL,
		GPUCount:   n.GPUCount,
		MemTotalKB: n.MemTotalKB,
		OwnedGPUs:  gpus,
	}, nil
}

func (r *cloudDriverRepo) InstanceExists(uuid string) (bool, error) {
	_, err := r.st.InstanceByUUID(uuid)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (r *cloudDriverRepo) HostNodeByToken(nodeToken string) (string, uint, error) {
	node, err := r.st.NodeByTokenHash(HashToken(nodeToken))
	if errors.Is(err, ErrNotFound) {
		return "", 0, cloudstore.ErrNotFound
	}
	if err != nil {
		return "", 0, err
	}
	instance, err := r.st.ProviderInstanceForNode(node.ID)
	if errors.Is(err, ErrNotFound) {
		return "", 0, cloudstore.ErrNotFound
	}
	if err != nil {
		return "", 0, err
	}
	return node.UUID, instance.ProviderID, nil
}
