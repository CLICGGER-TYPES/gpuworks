package store

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// SlurmClusterRepo adapts *Store's Slurm cluster queries and report writes to
// slurmmodel value projections without leaking GORM entities.
type SlurmClusterRepo struct {
	st *Store
}

// SlurmClusterRepo returns the store-backed repository for slurmcluster.
func (s *Store) SlurmClusterRepo() *SlurmClusterRepo {
	return &SlurmClusterRepo{st: s}
}

// SlurmClusterModel projects a store SlurmCluster row into a slurmmodel.Cluster.
func SlurmClusterModel(c SlurmCluster) slurmmodel.Cluster {
	return slurmmodel.Cluster{
		ID:                c.ID,
		CreatedAt:         c.CreatedAt,
		SlurmClusterName:  c.SlurmClusterName,
		RevokedAt:         c.RevokedAt,
		ProviderID:        c.ProviderID,
		ProviderClusterID: c.ProviderClusterID,
	}
}

// SlurmClusterModels projects a slice of store SlurmCluster rows into slurmmodel.Cluster values.
func SlurmClusterModels(rows []SlurmCluster) []slurmmodel.Cluster {
	out := make([]slurmmodel.Cluster, len(rows))
	for i, c := range rows {
		out[i] = SlurmClusterModel(c)
	}
	return out
}

func (r *SlurmClusterRepo) SlurmListRowCount(clusterID uint) (int, error) {
	return r.st.SlurmListRowCount(clusterID)
}

func (r *SlurmClusterRepo) ReplaceSlurmGPUNodes(clusterID uint, nodes []slurmmodel.GPUNode) (slurmmodel.ListChange, error) {
	rows := make([]SlurmGPUNode, len(nodes))
	for i, n := range nodes {
		rows[i] = SlurmGPUNode{
			Name:       n.Name,
			ListedOnly: n.ListedOnly,
			State:      n.State,
			Reason:     n.Reason,
			GPUs:       n.GPUs,
		}
	}
	change, err := r.st.ReplaceSlurmGPUNodes(clusterID, rows)
	return slurmmodel.ListChange{Replaced: change.Replaced, StatesUpdated: change.StatesUpdated}, err
}

func (r *SlurmClusterRepo) SlurmClusterNodeCounts() (map[uint]slurmmodel.NodeCounts, error) {
	rows, err := r.st.SlurmClusterNodeCounts()
	if err != nil {
		return nil, err
	}
	out := make(map[uint]slurmmodel.NodeCounts, len(rows))
	for k, v := range rows {
		out[k] = slurmmodel.NodeCounts{Enrolled: v.Enrolled, Online: v.Online}
	}
	return out, nil
}

func (r *SlurmClusterRepo) SlurmGPUNodeCounts() (map[uint]int, error) {
	return r.st.SlurmGPUNodeCounts()
}

func (r *SlurmClusterRepo) SlurmUnlistedNodeCounts(since time.Time) (map[uint]int, error) {
	return r.st.SlurmUnlistedNodeCounts(since)
}

func (r *SlurmClusterRepo) SlurmMissingNodes(clusterIDs ...uint) ([]slurmmodel.MissingNode, error) {
	rows, err := r.st.SlurmMissingNodes(clusterIDs...)
	if err != nil {
		return nil, err
	}
	out := make([]slurmmodel.MissingNode, len(rows))
	for i, n := range rows {
		out[i] = slurmmodel.MissingNode{
			ClusterID: n.ClusterID,
			Name:      n.Name,
			State:     n.State,
			Reason:    n.Reason,
			Enrolled:  n.Enrolled,
			NodeUUID:  n.NodeUUID,
		}
	}
	return out, nil
}

func (r *SlurmClusterRepo) SlurmClusterDeleteBlockers(clusterIDs ...uint) (map[uint]slurmmodel.DeleteBlockers, error) {
	rows, err := r.st.SlurmClusterDeleteBlockers(clusterIDs...)
	if err != nil {
		return nil, err
	}
	out := make(map[uint]slurmmodel.DeleteBlockers, len(rows))
	for k, v := range rows {
		out[k] = slurmmodel.DeleteBlockers{Online: v.Online, Instances: v.Instances, Deployments: v.Deployments}
	}
	return out, nil
}

func (r *SlurmClusterRepo) SlurmClustersWithSharedStorage() (map[uint]bool, error) {
	return r.st.SlurmClustersWithSharedStorage()
}

func (r *SlurmClusterRepo) SlurmClustersLastSeen(clusterIDs ...uint) (map[uint]time.Time, error) {
	return r.st.SlurmClustersLastSeen(clusterIDs...)
}
