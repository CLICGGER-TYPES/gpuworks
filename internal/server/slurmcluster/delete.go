package slurmcluster

import (
	"errors"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// DeleteStore is the store as DeleteEntry uses it, on behalf of whoever
// deletes: its *slurmmodel.InUseError refusals name only the users that
// caller may see. Every write is a transaction of its own.
type DeleteStore interface {
	EntryStore
	// SlurmClusterDeleteBlockers counts what keeps the entries from going
	// with their nodes; an entry nothing keeps is absent.
	SlurmClusterDeleteBlockers(clusterIDs ...uint) (map[uint]slurmmodel.DeleteBlockers, error)
	SlurmClusterNodes(clusterID uint) ([]slurmmodel.Node, error)
	// SlurmNodeUsers is the refusal the deployments that name any of the
	// nodes make, nil when none does.
	SlurmNodeUsers(nodeIDs ...uint) (*slurmmodel.InUseError, error)
	// RevokeSlurmCluster stops new nodes joining the entry, or answers
	// slurmmodel.ErrNotFound.
	RevokeSlurmCluster(uuid string) error
	// DeleteSlurmNode deletes a node no deployment uses, or answers
	// slurmmodel.ErrNotFound or a *slurmmodel.InUseError.
	DeleteSlurmNode(uuid string) error
	// DeleteSlurmCluster deletes an entry without nodes, or answers
	// slurmmodel.ErrNotFound or a *slurmmodel.InUseError.
	DeleteSlurmCluster(uuid string) error
}

// DeleteEntry deletes the entry uuid and forgets what the server remembered
// of it. It is KindNotFound when there is no such entry.
//
// An entry with nodes is kept, KindConflict: the nodes' agents belong to the
// cluster's health check, and deleting the nodes of a cluster that still runs
// it only brings them back. After the agents were uninstalled
// (docs/how-to/connect-slurm-nodes.md) the nodes are offline for good, and
// withNodes deletes the entry together with them. That is KindConflict too,
// with nothing revoked or deleted, while an agent is online, a node has
// instances or a deployment names a node; View says which beforehand
// (DeleteBlocker).
//
// With its nodes, the entry is revoked first, then the nodes go one by one,
// then the entry. A failure on the way leaves the entry revoked, with the
// nodes not yet deleted; deleting it again finishes. A node that cannot be
// deleted is KindConflict, whatever the reason. log may be nil.
func (m *Memory) DeleteEntry(st DeleteStore, log *slog.Logger, uuid string, withNodes bool) error {
	c, err := st.SlurmClusterByUUID(uuid)
	if err != nil {
		return lookup(err)
	}
	if withNodes {
		nodes, err := removableNodes(st, c.ID)
		if err != nil {
			return err
		}
		if err := deleteNodes(st, c, nodes); err != nil {
			return err
		}
		if log != nil {
			log.Info("slurm cluster nodes deleted with their entry", "cluster", c.Name, "nodes", len(nodes))
		}
	}
	if err := st.DeleteSlurmCluster(uuid); err != nil {
		var used *slurmmodel.InUseError
		if errors.As(err, &used) {
			return inUse(used)
		}
		return lookup(err)
	}
	m.Forget(c.ID)
	return nil
}

// removableNodes are the nodes of the entry id, refused when some cannot go:
// an agent is online, a node has instances, or a deployment names a node.
func removableNodes(st DeleteStore, id uint) ([]slurmmodel.Node, error) {
	blockers, err := st.SlurmClusterDeleteBlockers(id)
	if err != nil {
		return nil, internal(err)
	}
	switch b := blockers[id]; {
	case b.Online > 0:
		return nil, conflict(messages.ErrorSlurmClusterNodesOnline,
			"agents of the cluster are still connected: uninstall them first", map[string]any{"count": b.Online})
	case b.Instances > 0:
		return nil, conflict(messages.ErrorSlurmClusterNodesHaveInstances,
			"some nodes of the cluster have instances: stop their deployments first", map[string]any{"count": b.Instances})
	}
	nodes, err := st.SlurmClusterNodes(id)
	if err != nil {
		return nil, internal(err)
	}
	ids := make([]uint, len(nodes))
	for i, n := range nodes {
		ids[i] = n.ID
	}
	// A node a deployment names is not deleted (GWKS-558): say which
	// deployments before the entry is revoked or any node goes.
	used, err := st.SlurmNodeUsers(ids...)
	if err != nil {
		return nil, internal(err)
	}
	if used != nil {
		return nil, inUse(used)
	}
	return nodes, nil
}

// deleteNodes revokes the entry c, then deletes its nodes.
func deleteNodes(st DeleteStore, c Cluster, nodes []slurmmodel.Node) error {
	// Revoke before anything is deleted: a node deleted while the token still
	// works is enrolled again by the next health check run, and the entry
	// then has nodes it cannot be deleted with. The entry stays revoked if a
	// deletion below fails; revoked entries only stop taking new nodes.
	if err := st.RevokeSlurmCluster(c.UUID); err != nil {
		return lookup(err)
	}
	for _, n := range nodes {
		err := st.DeleteSlurmNode(n.UUID)
		if err == nil || errors.Is(err, slurmmodel.ErrNotFound) {
			continue
		}
		// A deployment that named the node since the check above.
		var used *slurmmodel.InUseError
		if errors.As(err, &used) {
			return inUse(used)
		}
		return &kindError{kind: KindConflict, err: err}
	}
	return nil
}

// inUse refuses a deletion for what still uses the entry or a node of it.
func inUse(used *slurmmodel.InUseError) error {
	return conflict(used.Code, used.Text, used.Params)
}
