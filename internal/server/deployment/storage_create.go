package deployment

import (
	"context"
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// StorageCreateStore finds the nodes a storage's targets name, saves the
// storage with its targets in one transaction and lists the nodes it applies
// to; *store.Store is one.
type StorageCreateStore interface {
	StorageTargetNodes
	CreateStorage(row *store.Storage, targets []store.StorageNode) (*store.Storage, error)
	NodesForStorage(storage *store.Storage) ([]store.Node, error)
}

// SyncRequester schedules a replay of a node's desired state and returns at
// once.
type SyncRequester interface {
	RequestSync(uuid string)
}

// StorageCreator is the use case of adding a storage.
type StorageCreator struct {
	store StorageCreateStore
	probe *StorageProber
	sync  SyncRequester
}

// NewStorageCreator is the creation over the store, the probe a shared
// storage has to pass and the sync that reaches the nodes, which may be nil.
func NewStorageCreator(st StorageCreateStore, probe *StorageProber, sync SyncRequester) *StorageCreator {
	return &StorageCreator{store: st, probe: probe, sync: sync}
}

// Create adds the storage req defines and returns its row. A shared storage
// is probed on one of its nodes first, so a storage that cannot mount is
// never saved, and one no node can write to is saved disabled (read-only) and
// is not the default.
//
// It is KindInvalid for a definition that breaks a rule and KindConflict when
// the probe could not run or failed (StorageProber.Probe) or when the name or
// the export is taken; a failed write is KindInternal. A refused create saves
// nothing, and a definition that breaks a rule reaches no node.
//
// Once the storage is saved, a sync is requested for every connected node it
// applies to, without waiting; nodes that cannot be read are left out.
func (c *StorageCreator) Create(ctx context.Context, req dto.StorageRequest) (*store.Storage, error) {
	row, targets, err := c.define(req)
	if err != nil {
		return nil, err
	}
	if err := ValidateStoragePaths(row, targets, c.probe.denied()); err != nil {
		return nil, err
	}
	if row.Type != proto.StorageLocal {
		probe, err := c.probe.onNode(ctx, req.ProbeNode, row, targets)
		if err != nil {
			return nil, err
		}
		if !probe.OK {
			return nil, conflict(productError(messages.ErrorStorageProbeFailed, probe.Message, map[string]any{"probe": probe}))
		}
		if !probe.Writable {
			row.Enabled = false
			row.IsDefault = false
		}
		row.TotalBytes, row.AvailableBytes = probe.TotalBytes, probe.AvailableBytes
	}
	created, err := c.store.CreateStorage(row, targets)
	if err != nil {
		return nil, storageNotSaved(err)
	}
	c.requestSync(created)
	return created, nil
}

// define reads a create request into a storage row and its node targets, and
// checks both.
func (c *StorageCreator) define(req dto.StorageRequest) (*store.Storage, []store.StorageNode, error) {
	row := &store.Storage{Enabled: true, AllNodes: true}
	if req.Name != nil {
		row.Name = strings.TrimSpace(*req.Name)
	}
	if req.Type != nil {
		row.Type = strings.TrimSpace(*req.Type)
	}
	if req.Enabled != nil {
		row.Enabled = *req.Enabled
	}
	if req.IsDefault != nil {
		row.IsDefault = *req.IsDefault
	}
	if req.AllNodes != nil {
		row.AllNodes = *req.AllNodes
	}
	if req.Path != nil {
		row.Path = strings.TrimSpace(*req.Path)
	}
	if req.Export != nil {
		row.Export = strings.TrimSpace(*req.Export)
	}
	if req.MountOptions != nil {
		row.MountOptions = strings.TrimSpace(*req.MountOptions)
	}
	if req.CachePath != nil {
		row.CachePath = strings.TrimSpace(*req.CachePath)
	}
	if req.CacheMaxBytes != nil {
		row.CacheMaxBytes = *req.CacheMaxBytes
	}
	if row.Path == "" && row.Type != proto.StorageLocal && row.Name != "" {
		row.Path = store.DefaultMountPoint(row.Name)
	}
	if err := ValidateStorage(row); err != nil {
		return nil, nil, err
	}
	if err := ValidateSubmittedMountOptions(row); err != nil {
		return nil, nil, err
	}
	var targets []store.StorageNode
	if req.Targets != nil {
		var err error
		if targets, err = StorageTargets(c.store, *req.Targets); err != nil {
			return nil, nil, err
		}
	}
	if !row.AllNodes && !store.StorageHasSelectors(targets) {
		return nil, nil, storageTargetInvalid("choose the nodes or labels this storage applies to", nil)
	}
	return row, targets, nil
}

// requestSync asks for the desired state, which carries the storages, to be
// sent again to each connected node the storage applies to.
func (c *StorageCreator) requestSync(row *store.Storage) {
	nodes, err := c.store.NodesForStorage(row)
	if err != nil || c.sync == nil {
		return
	}
	for _, node := range nodes {
		if c.probe.online(node.UUID) {
			c.sync.RequestSync(node.UUID)
		}
	}
}

// storageNotSaved is a new storage the store did not take: its name or its
// export is another storage's, a local one has no directory, or the write
// failed.
func storageNotSaved(err error) error {
	switch {
	case errors.Is(err, store.ErrStorageExportTaken):
		return conflict(productError(messages.ErrorStorageExportTaken, err.Error(), nil))
	case errors.Is(err, store.ErrStorageNameTaken):
		return conflict(productError(messages.ErrorStorageNameTaken, err.Error(), nil))
	case errors.Is(err, store.ErrStoragePathRequired):
		return invalid(productError(messages.ErrorStoragePathRequired, err.Error(), nil))
	}
	return internal(err)
}
