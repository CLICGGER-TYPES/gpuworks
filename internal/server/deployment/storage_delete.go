package deployment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// StorageStatesWithoutCopy are the model file states that provide neither a
// readable copy nor an unfinished operation to preserve. The storage page and
// the deletion pass the same source policy to their queries.
var StorageStatesWithoutCopy = []string{
	proto.MFMissing, proto.MFAbsent, proto.MFFailed,
	proto.MFDownloadRequired, proto.MFInsufficientDisk,
}

// StorageDeleteStore reads a storage, what uses it and the nodes it applies
// to, and removes it with the models that go with it in one transaction;
// *store.Store is one.
type StorageDeleteStore interface {
	StorageByID(id uint) (*store.Storage, error)
	StorageModelReferences(storageID uint, excludedStates []string) (store.StorageModelReferences, error)
	StorageInUse(users store.StorageUserIDs) error
	NodesForStorage(storage *store.Storage) ([]store.Node, error)
	ReadyStorageNodes(storageID uint, writable bool) ([]uint, error)
	DeleteStorage(id uint, modelIDs ...uint) error
}

// StorageDeleter is the use case of deleting a storage: the platform's
// records of it, never the files on it.
type StorageDeleter struct {
	store StorageDeleteStore
	peers *StoragePeers
	sync  DesiredStateSync
	log   *slog.Logger
}

// NewStorageDeleter is the storage deletion over the store, the control
// planes sharing the storage and the sync that reaches the nodes. sync and
// log may be nil.
func NewStorageDeleter(st StorageDeleteStore, peers *StoragePeers, sync DesiredStateSync, log *slog.Logger) *StorageDeleter {
	return &StorageDeleter{store: st, peers: peers, sync: sync, log: log}
}

// Delete removes a storage and the models with no copy elsewhere. A refusal
// names the users of the storage that caller may see.
//
// It is KindNotFound for a storage that does not exist, and KindConflict
// when a deployment or an instance still uses it or one of the models that
// would go, when it is the default storage, or when a node has not confirmed
// a cache deletion. A refused delete removes nothing and reaches no node.
//
// Once the storage is gone, this control plane's heartbeat is withdrawn from
// it and every connected node it applied to is synced, one after another.
// That is best effort: what fails is logged and the delete stands.
func (d *StorageDeleter) Delete(ctx context.Context, caller store.TenantID, id uint) error {
	row, err := d.store.StorageByID(id)
	if err != nil {
		return storageRefusal(caller, err)
	}
	models, inUse, err := d.removalScope(id)
	if err != nil {
		return storageRefusal(caller, err)
	}
	if inUse.Any() {
		// What the deletion's own transaction would refuse it for, read on
		// the read pool before anything else is done; the transaction
		// checks again.
		return storageRefusal(caller, d.store.StorageInUse(inUse))
	}
	nodes, err := d.store.NodesForStorage(row)
	if err != nil {
		return storageRefusal(caller, err)
	}
	// Read before the delete, which removes the node states too.
	writers, err := d.writers(row, nodes)
	if err != nil {
		return storageRefusal(caller, err)
	}
	if err := d.store.DeleteStorage(id, models...); err != nil {
		return storageRefusal(caller, err)
	}
	if err := d.tellNodes(ctx, row, writers, nodes); err != nil && d.log != nil {
		d.log.Warn("storage node cleanup failed", "storage_id", id, "error", err)
	}
	return nil
}

// removalScope is the models that go with the storage, those with no copy
// elsewhere, and what uses the storage or one of them.
func (d *StorageDeleter) removalScope(id uint) ([]uint, store.StorageUserIDs, error) {
	refs, err := d.store.StorageModelReferences(id, StorageStatesWithoutCopy)
	if err != nil {
		return nil, store.StorageUserIDs{}, err
	}
	keep := make(map[uint]bool)
	for _, modelID := range refs.OtherModelIDs {
		keep[modelID] = true
	}
	models := slices.DeleteFunc(refs.ModelIDs, func(id uint) bool { return keep[id] })
	inUse := refs.DirectUsers
	for _, user := range refs.ModelUsers {
		if !keep[user.ModelID] {
			inUse.DeploymentIDs = append(inUse.DeploymentIDs, user.ID)
		}
	}
	slices.Sort(inUse.DeploymentIDs)
	inUse.DeploymentIDs = slices.Compact(inUse.DeploymentIDs)
	return models, inUse, nil
}

// writers are the connected ones of nodes that can write a shared storage,
// where this control plane keeps a heartbeat; a local one has none.
func (d *StorageDeleter) writers(row *store.Storage, nodes []store.Node) ([]*store.Node, error) {
	if !proto.StorageShared(row.Type) {
		return nil, nil
	}
	ids, err := d.store.ReadyStorageNodes(row.ID, true)
	if err != nil {
		return nil, err
	}
	byID := make(map[uint]*store.Node, len(nodes))
	for i := range nodes {
		byID[nodes[i].ID] = &nodes[i]
	}
	var writers []*store.Node
	for _, nodeID := range ids {
		if node := byID[nodeID]; node != nil && d.peers.connected(node.UUID) {
			writers = append(writers, node)
		}
	}
	return writers, nil
}

// tellNodes withdraws the heartbeat from a deleted storage and syncs the
// nodes it applied to; the error is every one that failed.
func (d *StorageDeleter) tellNodes(ctx context.Context, row *store.Storage, writers []*store.Node, nodes []store.Node) error {
	var failed error
	if len(writers) > 0 {
		failed = errors.Join(failed, d.peers.withdraw(ctx, row, writers))
	}
	if d.sync == nil {
		return failed
	}
	for _, node := range nodes {
		if !d.peers.connected(node.UUID) {
			continue
		}
		if err := d.sync.SyncNodeContext(ctx, node.UUID); err != nil {
			failed = errors.Join(failed, fmt.Errorf("sync storage state to node %s: %w", node.UUID, err))
		}
	}
	return failed
}

// storageRefusal is a delete the store did not take: the storage does not
// exist, it is the default or still used, a cache deletion is unconfirmed,
// or a read or the write failed. The users it names are those caller may see.
func storageRefusal(caller store.TenantID, err error) error {
	var inUse *store.InUseError
	switch {
	case errors.Is(err, store.ErrNotFound):
		return notFound(err)
	case errors.Is(err, store.ErrCacheDeletionPending):
		return conflict(err)
	case errors.As(err, &inUse):
		return conflict(wrapProductError(inUse.Code, inUse.Error(), inUse.Params(caller), inUse))
	case errors.Is(err, store.ErrStorageIsDefault):
		return conflict(productError(messages.ErrorStorageIsDefault, "the default storage cannot be deleted until another storage is set as the default", nil))
	}
	return internal(err)
}
