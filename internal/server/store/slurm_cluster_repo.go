package store

import (
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// SlurmClusterRepo adapts *Store's Slurm cluster queries and writes to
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
		ID:                    c.ID,
		UUID:                  c.UUID,
		Name:                  c.Name,
		Token:                 c.Token,
		CreatedAt:             c.CreatedAt,
		SlurmClusterName:      c.SlurmClusterName,
		ServerURL:             c.ServerURL,
		RunAs:                 c.RunAs,
		AccountUser:           c.AccountUser,
		InstallDir:            c.InstallDir,
		ScriptDir:             c.ScriptDir,
		SbatchArgs:            c.SbatchArgs,
		IdleReturnSeconds:     c.IdleReturnSeconds,
		PendingTimeoutSeconds: c.PendingTimeoutSeconds,
		RevokedAt:             c.RevokedAt,
		ProviderID:            c.ProviderID,
		ProviderClusterID:     c.ProviderClusterID,
	}
}

// SlurmClusterOf is the row a slurmmodel.Cluster was projected from, without
// what the projection leaves out: TokenHash and UpdatedAt.
func SlurmClusterOf(c slurmmodel.Cluster) SlurmCluster {
	return SlurmCluster{
		ID:                    c.ID,
		UUID:                  c.UUID,
		Name:                  c.Name,
		Token:                 c.Token,
		CreatedAt:             c.CreatedAt,
		SlurmClusterName:      c.SlurmClusterName,
		ServerURL:             c.ServerURL,
		RunAs:                 c.RunAs,
		AccountUser:           c.AccountUser,
		InstallDir:            c.InstallDir,
		ScriptDir:             c.ScriptDir,
		SbatchArgs:            c.SbatchArgs,
		IdleReturnSeconds:     c.IdleReturnSeconds,
		PendingTimeoutSeconds: c.PendingTimeoutSeconds,
		RevokedAt:             c.RevokedAt,
		ProviderID:            c.ProviderID,
		ProviderClusterID:     c.ProviderClusterID,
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

// slurmEntry projects one row read or written, with ErrNotFound as the
// projection's own.
func slurmEntry(c *SlurmCluster, err error) (slurmmodel.Cluster, error) {
	if errors.Is(err, ErrNotFound) {
		return slurmmodel.Cluster{}, slurmmodel.ErrNotFound
	}
	if err != nil {
		return slurmmodel.Cluster{}, err
	}
	return SlurmClusterModel(*c), nil
}

func (r *SlurmClusterRepo) SlurmClusterByUUID(uuid string) (slurmmodel.Cluster, error) {
	return slurmEntry(r.st.SlurmClusterByUUID(uuid))
}

func (r *SlurmClusterRepo) SlurmClusterByID(id uint) (slurmmodel.Cluster, error) {
	return slurmEntry(r.st.SlurmClusterByID(id))
}

func (r *SlurmClusterRepo) SlurmClusterByAnyToken(token string) (slurmmodel.Cluster, error) {
	return slurmEntry(r.st.SlurmClusterByAnyToken(token))
}

func (r *SlurmClusterRepo) CreateSlurmCluster(c slurmmodel.Cluster) (slurmmodel.Cluster, error) {
	return slurmEntry(r.st.CreateSlurmCluster(SlurmClusterOf(c)))
}

func (r *SlurmClusterRepo) UpdateSlurmCluster(c slurmmodel.Cluster) (slurmmodel.Cluster, error) {
	return slurmEntry(r.st.UpdateSlurmCluster(SlurmClusterOf(c)))
}

// HasProvider says whether the cloud account id exists.
func (r *SlurmClusterRepo) HasProvider(id uint) (bool, error) {
	_, err := r.st.GetProvider(id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// CloudAccounts lists the cloud accounts, without their credentials.
func (r *SlurmClusterRepo) CloudAccounts() ([]slurmmodel.Account, error) {
	rows, err := r.st.ListProviders()
	if err != nil {
		return nil, err
	}
	out := make([]slurmmodel.Account, len(rows))
	for i, p := range rows {
		out[i] = slurmmodel.Account{ID: p.ID, Name: p.Name, Kind: p.Kind}
	}
	return out, nil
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

// SlurmClusterDeletion is the repository as one caller deletes an entry with
// it: its refusals are worded for that caller's tenant.
type SlurmClusterDeletion struct {
	*SlurmClusterRepo
	by Deleter
}

// DeletingAs is the repository for a deletion that by asks for.
func (r *SlurmClusterRepo) DeletingAs(by Deleter) *SlurmClusterDeletion {
	return &SlurmClusterDeletion{SlurmClusterRepo: r, by: by}
}

// refusal is err as the projection answers it: ErrNotFound as the
// projection's own, a refused deletion as the caller may read it, anything
// else as it is.
func (d *SlurmClusterDeletion) refusal(err error) error {
	var used *InUseError
	switch {
	case errors.Is(err, ErrNotFound):
		return slurmmodel.ErrNotFound
	case errors.As(err, &used):
		return d.inUse(used)
	}
	return err
}

func (d *SlurmClusterDeletion) inUse(used *InUseError) *slurmmodel.InUseError {
	return &slurmmodel.InUseError{Code: used.Code, Text: used.Error(), Params: used.Params(d.by.Tenant)}
}

// SlurmClusterNodes lists the nodes of an entry.
func (d *SlurmClusterDeletion) SlurmClusterNodes(clusterID uint) ([]slurmmodel.Node, error) {
	rows, err := d.st.SlurmClusterNodes(clusterID)
	if err != nil {
		return nil, err
	}
	out := make([]slurmmodel.Node, len(rows))
	for i, n := range rows {
		out[i] = slurmmodel.Node{ID: n.ID, UUID: n.UUID}
	}
	return out, nil
}

// SlurmNodeUsers is the refusal the deployments that name any of an entry's
// nodes make (SlurmClusterNodesInUse), nil when none does. It is a read ahead
// of the deletion, which decides again.
func (d *SlurmClusterDeletion) SlurmNodeUsers(nodeIDs ...uint) (*slurmmodel.InUseError, error) {
	refs, err := d.st.NodeDeploymentReferences(nodeIDs...)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	return d.inUse(SlurmClusterNodesInUse(refs)), nil
}

func (d *SlurmClusterDeletion) RevokeSlurmCluster(uuid string) error {
	return d.refusal(d.st.RevokeSlurmCluster(uuid))
}

// DeleteSlurmNode deletes one node as the caller does, taking no deployment
// with it.
func (d *SlurmClusterDeletion) DeleteSlurmNode(uuid string) error {
	_, err := d.st.DeleteNodeAndDeployments(uuid, false, d.by)
	return d.refusal(err)
}

func (d *SlurmClusterDeletion) DeleteSlurmCluster(uuid string) error {
	return d.refusal(d.st.DeleteSlurmCluster(uuid))
}
