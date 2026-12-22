package store

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// NodeReapChunk is the most nodes one transaction of an internal deletion
// (DeleteNodes: a sweep, a reaper) deletes; the writer is yielded between
// chunks. TestDeleteNodesChunkHoldsTheWriterBriefly holds a chunk under the
// 100 ms writer budget at the target scale, with heartbeats writing
// meanwhile (ADR 0138 decision 3).
//
// The chunk is really a budget of rows, counted in nodes. A transaction
// costs about 35 ms whatever its size (the nodes read, the scan of
// deployments, the instance counts) plus 1.6 to 3.7 ms a node, almost all
// of it index upkeep for the node's model_files and image_nodes rows. It was
// calibrated on a fleet of 1000 nodes with about 20 model copies and 30
// image versions a node: 16 nodes come to 61 to 94 ms, while 25 averaged
// 113 ms. A fleet with many more copies a node exceeds the budget at the
// same count; a chunk sized by rows is the follow-up ADR 0138 lists.
const NodeReapChunk = 16

// nodeDeleteOptions are what a node deletion may take with it.
type nodeDeleteOptions struct {
	// withIdleDeployments: the deployments that keep a node go with it when
	// by may delete them all with it (Deleter.MayDeleteWith).
	withIdleDeployments bool
	// by is who deletes: the API's caller, or PlatformProcess for the
	// platform's own deletions, which take no deployment.
	by Deleter
}

// NodeDeleteResult is what became of one node a deletion named.
type NodeDeleteResult struct {
	UUID string
	// Err is nil when the node was deleted, ErrNotFound when there was no
	// such node, and the refusal when it was kept: *InUseError
	// (NODE_IN_USE, NODE_DELETE_HAS_INSTANCES) or ErrCacheDeletionPending.
	Err error
	// Deployments are the deployments deleted with the node.
	Deployments []DeploymentReference
}

// nodeDeletion is what deleting a set of nodes leaves to announce once the
// transaction commits.
type nodeDeletion struct {
	results     []NodeDeleteResult
	nodes       []Node
	deployments map[uint]deletedDeployment
	removals    []InstanceEvent
	leftWith    []string
}

// deleteNodesTx removes the nodes uuids in tx and clears the records that
// point at them (ADR 0138 decision 1): first every read of the set, which
// decides each node (deleted, not found, or refused as DeleteNodeAndDeployments
// says); then, for the nodes it deletes, one statement per table however many
// they are, leaf to root: the idle deployments that go with them
// (deleteDeploymentsTx), their rows only waiting to be removed
// (deleteInstancesTx), the platform rows keyed by node, the tombstones in
// one insert, and the node rows. A refused node keeps every row. Node rows
// and their children are platform data, written through tx; the deployments
// and instances of every tenant are read and deleted across tenants.
func deleteNodesTx(tx *gorm.DB, uuids []string, opt nodeDeleteOptions) (nodeDeletion, error) {
	var out nodeDeletion
	uuids = uniqueStrings(uuids)
	byUUID := make(map[string]Node, len(uuids))
	if err := inChunks(uuids, func(chunk []string) error {
		var rows []Node
		if err := tx.Where("uuid IN ?", chunk).Find(&rows).Error; err != nil {
			return err
		}
		for _, n := range rows {
			byUUID[n.UUID] = n
		}
		return nil
	}); err != nil {
		return out, err
	}
	ids := make([]uint, 0, len(byUUID))
	for _, n := range byUUID {
		ids = append(ids, n.ID)
	}
	slices.Sort(ids)
	refusals, refs, err := nodeRefusals(tx, ids, opt)
	if err != nil {
		return out, err
	}
	var doomed, depIDs []uint
	for _, uuid := range uuids {
		n, ok := byUUID[uuid]
		switch {
		case !ok:
			out.results = append(out.results, NodeDeleteResult{UUID: uuid, Err: ErrNotFound})
		case refusals[n.ID] != nil:
			out.results = append(out.results, NodeDeleteResult{UUID: uuid, Err: refusals[n.ID]})
		default:
			out.results = append(out.results, NodeDeleteResult{UUID: uuid, Deployments: refs[n.ID]})
			out.nodes = append(out.nodes, n)
			doomed = append(doomed, n.ID)
			for _, ref := range refs[n.ID] {
				depIDs = append(depIDs, ref.ID)
			}
		}
	}
	if len(doomed) == 0 {
		return out, nil
	}
	if out.deployments, err = deleteDeploymentsTx(tx, sortedUnique(depIDs)); err != nil {
		if errors.Is(err, ErrNotFound) {
			// Somebody deleted one since it was listed: the nodes are still
			// there, so this is a changed state, not a missing node.
			return out, ErrStateChanged
		}
		return out, err
	}
	var leavingIDs []uint
	if err := acrossTenants(tx).db.Model(&Instance{}).Where("node_id IN ? AND state IN ?", doomed, nodeLeavingStates).Pluck("id", &leavingIDs).Error; err != nil {
		return out, err
	}
	leaving, removed, err := deleteInstancesTx(tx, leavingIDs)
	if err != nil {
		return out, err
	}
	out.removals = removed
	for _, inst := range leaving {
		out.leftWith = append(out.leftWith, inst.UUID)
	}
	if err := deleteNodeRows(tx, doomed); err != nil {
		return out, err
	}
	if err := rememberDeletedNodes(tx, out.nodes, time.Now().UTC()); err != nil {
		return out, err
	}
	if err := forgetSlurmListedNodes(tx, out.nodes); err != nil {
		return out, err
	}
	return out, tx.Where("id IN ?", doomed).Delete(&Node{}).Error
}

// nodeRefusals reads, for the nodes ids, what keeps each one, in a fixed
// number of queries however many they are: the deployments that use it
// (nodeReferenceSet), the instances on it that are not only leaving and
// belong to no deployment that uses it, and a cache deletion its agent has
// not confirmed. It answers the refusal of each node kept and, for the
// others, the deployments that go with it.
func nodeRefusals(tx *gorm.DB, ids []uint, opt nodeDeleteOptions) (map[uint]error, map[uint][]DeploymentReference, error) {
	refusals := map[uint]error{}
	if len(ids) == 0 {
		return refusals, nil, nil
	}
	refs, users, err := nodeReferenceSet(tx, ids)
	if err != nil {
		return nil, nil, err
	}
	byNode := map[uint][]DeploymentReference{}
	for _, ref := range refs {
		for _, node := range users[ref.ID] {
			byNode[node] = append(byNode[node], ref)
		}
	}
	var running []struct {
		NodeID uint
		N      int
	}
	if err := acrossTenants(tx).db.Model(&Instance{}).Select("node_id, COUNT(*) AS n").
		Where("node_id IN ? AND state NOT IN ?", ids, nodeLeavingStates).Group("node_id").Scan(&running).Error; err != nil {
		return nil, nil, err
	}
	instances := make(map[uint]int, len(running))
	for _, r := range running {
		instances[r.NodeID] = r.N
	}
	pending, err := pendingModelRemovalNodes(tx, ids)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		switch kept := byNode[id]; {
		case len(kept) > 0 && (!opt.withIdleDeployments || !opt.by.MayDeleteWith(kept)):
			refusals[id] = NodeInUse(kept, opt.by)
		case instances[id] > 0:
			// The deployments that go with the node run nothing, so an
			// instance left on it that is not only leaving belongs to no
			// deployment row; it still keeps the node.
			refusals[id] = NodeHasInstances(instances[id])
		case slices.Contains(pending, id):
			refusals[id] = ErrCacheDeletionPending
		}
	}
	return refusals, byNode, nil
}

// nodeKeyedRows are the platform rows that hang off a node by node_id and
// go with it: its storage selection, reports and pending operations (so no
// orphan can trigger later cache work), model
// copies, image versions, bootstrap tokens and SSH credentials, network
// attachments, cards and card-health episodes, and the pushed state that
// holds or keeps it (ADR 0138 decision 7).
var nodeKeyedRows = []any{
	&StorageNode{}, &StorageNodeState{}, &StorageCacheOperation{},
	&ModelFile{}, &ImageNode{}, &ProviderBootstrapToken{}, &NodeSSHCredential{},
	&NetworkAttachment{}, &GPU{}, &CardHealthEpisode{},
	&pstate.NodeHold{}, &pstate.CapacityKeep{},
}

// nodeRowsOf selects the rows of the nodes ids by node_id. A node's id is
// never 0, so the node_id > 0 term selects nothing more; it is there so
// that model_files and image_nodes can use their partial node indexes
// (migration_node_child_indexes.go), which only a statement stating that
// term can use.
func nodeRowsOf(tx *gorm.DB, ids []uint) *gorm.DB {
	return tx.Where("node_id IN ? AND node_id > 0", ids)
}

// deleteNodeRows deletes the platform rows keyed by the nodes ids, one
// statement per table: nodeKeyedRows, the notice parameters of the pushed
// holds of those nodes, and unlinks the cloud instances that were them.
func deleteNodeRows(tx *gorm.DB, ids []uint) error {
	return inChunks(ids, func(chunk []uint) error {
		for _, model := range nodeKeyedRows {
			if err := nodeRowsOf(tx, chunk).Delete(model).Error; err != nil {
				return err
			}
		}
		entries := make([]string, len(chunk))
		for i, id := range chunk {
			entries[i] = strconv.FormatUint(uint64(id), 10)
		}
		if err := tx.Where("kind = ? AND entry IN ?", extapi.KindNodeHolds, entries).Delete(&pstate.NoticeParam{}).Error; err != nil {
			return err
		}
		return tx.Model(&ProviderInstance{}).Where("node_id IN ?", chunk).Update("node_id", 0).Error
	})
}

// rememberDeletedNodes writes the tombstones of nodes (DeletedNode) in one
// insert, in the transaction that deletes them; a node deleted again under
// a UUID it reused replaces the older row.
func rememberDeletedNodes(tx *gorm.DB, nodes []Node, at time.Time) error {
	if len(nodes) == 0 {
		return nil
	}
	rows := make([]DeletedNode, len(nodes))
	for i, n := range nodes {
		rows[i] = DeletedNode{UUID: n.UUID, Name: n.DisplayName(), DeletedAt: at}
	}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(&rows, setChunk).Error
}

// forgetSlurmListedNodes takes the Slurm nodes among nodes, which left their
// clusters, off the lists their entries' agents last reported, in the
// transaction that deletes them, in one statement however many entries they
// are in: the list may be the last one an agent reported before a node went,
// and no agent may be left to report a newer one. A node that is still in its
// cluster is listed again by the next report.
func forgetSlurmListedNodes(tx *gorm.DB, nodes []Node) error {
	var listed [][]any
	for _, n := range nodes {
		if n.SlurmClusterID != 0 && n.SlurmNode != "" {
			listed = append(listed, []any{n.SlurmClusterID, n.SlurmNode})
		}
	}
	return inChunks(listed, func(chunk [][]any) error {
		return tx.Where("(cluster_id, name) IN ?", chunk).Delete(&SlurmGPUNode{}).Error
	})
}

// DeleteNodes removes the nodes uuids for an internal path (a sweep, a
// rollback, a reaper) in transactions of at most NodeReapChunk nodes,
// yielding the writer between them, and answers what became of each, in
// the order asked, repeats once. It deletes no deployment: a node one uses
// is kept. A chunk whose transaction fails is tried again one node per
// transaction, so a node whose rows cannot be deleted keeps only itself,
// with the failure as its result, and the error answered is the first
// such failure.
func (s *Store) DeleteNodes(uuids []string) ([]NodeDeleteResult, error) {
	uuids = uniqueStrings(uuids)
	out := make([]NodeDeleteResult, 0, len(uuids))
	var first error
	for start := 0; start < len(uuids); start += NodeReapChunk {
		chunk := uuids[start:min(start+NodeReapChunk, len(uuids))]
		results, err := s.deleteNodes(chunk, nodeDeleteOptions{by: PlatformProcess})
		if err == nil {
			out = append(out, results...)
			continue
		}
		for _, uuid := range chunk {
			one, err := s.deleteNodes([]string{uuid}, nodeDeleteOptions{by: PlatformProcess})
			if err != nil {
				first = cmp.Or(first, err)
				one = []NodeDeleteResult{{UUID: uuid, Err: err}}
			}
			out = append(out, one...)
		}
	}
	return out, first
}

// deleteNodes runs deleteNodesTx in one transaction and announces what it
// deleted once that commits.
func (s *Store) deleteNodes(uuids []string, opt nodeDeleteOptions) ([]NodeDeleteResult, error) {
	var gone nodeDeletion
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		gone, err = deleteNodesTx(tx, uuids, opt)
		return err
	}); err != nil {
		return nil, err
	}
	s.publishNodeDeletion(gone)
	return gone.results, nil
}

// publishNodeDeletion announces a committed node deletion: the deployments
// and instances that went with the nodes, and each node, on the node topic
// and as NodeDeleted on NodeFleetTopic, where what the server keeps of the
// node in memory is forgotten (ADR 0138 decision 6).
func (s *Store) publishNodeDeletion(gone nodeDeletion) {
	for depID, rows := range gone.deployments {
		s.publishDeletedDeployment(depID, rows)
	}
	for _, ev := range gone.removals {
		s.observe(ev, nil)
	}
	// The rows that went with the nodes are deleted instances like any
	// other: what is cached by the instance generation (the gateway's
	// routes, wake leases) is stale without them (GWKS-599).
	for _, inst := range gone.leftWith {
		s.Bus.PublishChange("instance", inst, "deleted")
	}
	for _, n := range gone.nodes {
		s.clearCrossSourceConflictNode(n.ID)
		s.publishNode(n.UUID, fmt.Sprintf("deleted:%d", n.ID))
		s.publishNodeFleet(n.ID, NodeDeleted)
	}
}

// uniqueStrings is values without repeats, in the order first seen.
func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
