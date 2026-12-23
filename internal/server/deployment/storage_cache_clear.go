package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelcache"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// storageCacheEvictTimeout bounds the deletion of one file on a node.
const storageCacheEvictTimeout = 30 * time.Second

// StorageCacheStore reads a storage, its nodes and what they cached of it,
// reserves a node for deletions and records each deletion before and after
// the node makes it; *store.Store is one.
type StorageCacheStore interface {
	StorageByID(id uint) (*store.Storage, error)
	NodesForStorage(storage *store.Storage) ([]store.Node, error)
	NodeCacheEntries(storageID, nodeID uint) ([]modelcache.Entry, error)
	PendingCacheDeletions(storageID, nodeID uint) ([]store.ModelFile, error)
	TryEvictNodeCache(nodeID uint) (release func(), ok bool)
	ModelFileByID(id uint) (*store.ModelFile, error)
	InvalidateCacheDisk(storageID, nodeID uint) error
	BeginCacheDeletion(row *store.ModelFile) (*store.ModelFile, error)
	CompleteCacheDeletion(row *store.ModelFile) error
}

// StorageCacheClearer is the use case of clearing the node caches of an
// nfs_cache storage: the copies on the nodes, never the files of the storage.
type StorageCacheClearer struct {
	store  StorageCacheStore
	online func(uuid string) bool
	call   func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)
}

// NewStorageCacheClearer is the clearing over the store and the nodes'
// agents: online reports one connected (nil counts every node), call is a
// short RPC to it (nil when the server has none).
func NewStorageCacheClearer(st StorageCacheStore, online func(uuid string) bool, call func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)) *StorageCacheClearer {
	return &StorageCacheClearer{store: st, online: online, call: call}
}

// StorageCacheCleared is what a clear removed and what it could not.
type StorageCacheCleared struct {
	Removed    int
	FreedBytes int64
	// Failures are in the order they happened: one for a node that could
	// not be cleared at all, one for each file that could not be deleted.
	Failures []StorageCacheFailure
}

// StorageCacheFailure is why a node, or one file on it, was not cleared.
type StorageCacheFailure struct {
	NodeUUID, NodeName, Message string
}

// FailedNodes counts the nodes with a failure, since one node can fail on
// several files.
func (c StorageCacheCleared) FailedNodes() int {
	nodes := map[string]bool{}
	for _, failure := range c.Failures {
		nodes[failure.NodeUUID] = true
	}
	return len(nodes)
}

func (c *StorageCacheCleared) fail(node *store.Node, message string) {
	c.Failures = append(c.Failures, StorageCacheFailure{NodeUUID: node.UUID, NodeName: node.DisplayName(), Message: message})
}

// Clear deletes the unused node caches of storage id, on the node onlyNode
// or, when it is empty, on every node the storage applies to, one after
// another. A cache an instance or an active deployment reads, one still
// being copied and one the storage no longer holds stay; a deletion a node
// has not confirmed yet is asked for again.
//
// It is KindNotFound for a storage that does not exist and KindInvalid for
// one without node caches or a node it does not apply to. A server that
// cannot call its nodes refuses with NODE_RPC_UNAVAILABLE, a
// *messages.Refusal. A refused clear changes nothing and asks no node.
//
// What fails on a node or for a file is a failure of the result, not an
// error: the rest is still cleared. An offline node is one unless nothing is
// cached on it.
func (c *StorageCacheClearer) Clear(ctx context.Context, id uint, onlyNode string) (StorageCacheCleared, error) {
	var out StorageCacheCleared
	row, err := c.store.StorageByID(id)
	if errors.Is(err, store.ErrNotFound) {
		return out, notFound(err)
	}
	if err != nil {
		return out, internal(err)
	}
	if row.Type != proto.StorageNFSCache {
		return out, invalid(productError(messages.ErrorStorageTypeInvalid, "only an nfs_cache storage has node caches", nil))
	}
	nodes, err := c.store.NodesForStorage(row)
	if err != nil {
		return out, internal(err)
	}
	if c.call == nil {
		return out, messages.Persistent(messages.ErrorNodeRPCUnavailable, nil, "node RPC is not configured")
	}
	matched := onlyNode == ""
	for i := range nodes {
		node := &nodes[i]
		if onlyNode != "" && node.UUID != onlyNode {
			continue
		}
		matched = true
		if c.online != nil && !c.online(node.UUID) {
			c.skipOffline(row.ID, node, &out)
			continue
		}
		c.clearNode(ctx, row.ID, node, &out)
	}
	if !matched {
		return out, invalid(productError(messages.ErrorFieldInvalid, "node is unknown or outside storage scope", nil))
	}
	return out, nil
}

// skipOffline records an offline node as a failure, unless nothing is cached
// on it: it has nothing to clear then, and failing on it would stop a switch
// of the storage's type the server would accept.
func (c *StorageCacheClearer) skipOffline(storageID uint, node *store.Node, out *StorageCacheCleared) {
	entries, pending, err := c.cachedOn(storageID, node.ID)
	switch {
	case err != nil:
		out.fail(node, err.Error())
	case len(entries) > 0 || len(pending) > 0:
		out.fail(node, "node is offline")
	}
}

// clearNode deletes what may go on a connected node. The node stays reserved
// against launches until the last file is done.
func (c *StorageCacheClearer) clearNode(ctx context.Context, storageID uint, node *store.Node, out *StorageCacheCleared) {
	release, reserved := c.store.TryEvictNodeCache(node.ID)
	if !reserved {
		out.fail(node, "cache is being prepared for a launch; retry later")
		return
	}
	defer release()
	entries, pending, err := c.cachedOn(storageID, node.ID)
	if err != nil {
		out.fail(node, err.Error())
		return
	}
	ids := make([]uint, 0, len(entries)+len(pending))
	for _, entry := range entries {
		if entry.Evictable() {
			ids = append(ids, entry.ID)
		}
	}
	for _, file := range pending {
		ids = append(ids, file.ID)
	}
	for _, id := range ids {
		freed, err := c.deleteFile(ctx, storageID, node, id)
		if err != nil {
			out.fail(node, err.Error())
			continue
		}
		out.FreedBytes += freed
		out.Removed++
	}
}

// cachedOn is what a node holds of the storage's cache, and the deletions it
// has not confirmed.
func (c *StorageCacheClearer) cachedOn(storageID, nodeID uint) ([]modelcache.Entry, []store.ModelFile, error) {
	entries, err := c.store.NodeCacheEntries(storageID, nodeID)
	if err != nil {
		return nil, nil, err
	}
	pending, err := c.store.PendingCacheDeletions(storageID, nodeID)
	if err != nil {
		return nil, nil, err
	}
	return entries, pending, nil
}

// deleteFile deletes one file on a reserved node and returns the bytes it
// freed. The deletion is recorded before the node is asked, and the record
// of the file goes only once the node confirmed that very deletion, so one
// that fails in between is asked for again by a later clear.
func (c *StorageCacheClearer) deleteFile(ctx context.Context, storageID uint, node *store.Node, id uint) (int64, error) {
	file, err := c.store.ModelFileByID(id)
	if err != nil {
		return 0, err
	}
	if err := c.store.InvalidateCacheDisk(storageID, node.ID); err != nil {
		return 0, err
	}
	file, err = c.store.BeginCacheDeletion(file)
	if err != nil {
		return 0, err
	}
	if err := c.evict(ctx, node.UUID, file); err != nil {
		return 0, err
	}
	if err := c.store.InvalidateCacheDisk(storageID, node.ID); err != nil {
		return 0, err
	}
	if err := c.store.CompleteCacheDeletion(file); err != nil {
		return 0, errors.New("cache index deletion failed")
	}
	return max(file.SizeBytes, file.Downloaded), nil
}

// evict asks the node to delete file and waits for its confirmation: this
// path, under this deletion's id, removed.
func (c *StorageCacheClearer) evict(ctx context.Context, nodeUUID string, file *store.ModelFile) error {
	callCtx, cancel := context.WithTimeout(ctx, storageCacheEvictTimeout)
	defer cancel()
	raw, err := c.call(callCtx, nodeUUID, proto.RPCCacheEvict, map[string]string{"path": file.Path, "eviction_id": file.TransferID})
	if err != nil {
		return err
	}
	var result struct {
		Removed    bool   `json:"removed"`
		Path       string `json:"path"`
		EvictionID string `json:"eviction_id"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || !result.Removed || result.Path != filepath.Clean(file.Path) || result.EvictionID != file.TransferID {
		return errors.New("node did not confirm cache removal")
	}
	return nil
}
