package store

import (
	"errors"
	"path/filepath"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

func addSharedModelRemovalTarget(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasTable(&ModelFile{}) {
		return nil
	}
	for _, field := range []string{"RemovalNodeID", "RemovalMount"} {
		if !m.HasColumn(&ModelFile{}, field) {
			if err := m.AddColumn(&ModelFile{}, field); err != nil {
				return err
			}
		}
	}
	return nil
}

type CacheEvictionPath struct {
	File     ModelFile
	Absolute string
}

// BindCacheEvictionPaths preserves a legacy relative cache's original target
// before any removal. If a later request sees a different cache root, the
// absolute path still points to the original copy.
func (s *Store) BindCacheEvictionPaths(storage *Storage, paths []CacheEvictionPath) error {
	if len(paths) == 0 {
		return nil
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := checkEvictionStorageRevision(tx, storage); err != nil {
			return err
		}
		for _, binding := range paths {
			file := binding.File
			res := tx.Model(&ModelFile{}).Where("id = ? AND path = ? AND state = ? AND COALESCE(transfer_id, '') = ?", file.ID, file.Path, file.State, file.TransferID).Update("path", binding.Absolute)
			if err := checkedRemovalUpdate(res); err != nil {
				return err
			}
		}
		return nil
	})
}

func checkEvictionStorageRevision(tx *gorm.DB, storage *Storage) error {
	var current Storage
	if err := tx.Select("updated_at").First(&current, storage.ID).Error; err != nil {
		return err
	}
	if !current.UpdatedAt.Equal(storage.UpdatedAt) {
		return ErrStateChanged
	}
	return nil
}

// BeginStorageFileRemoval runs with the caller's deletion reservation.
// It withdraws the shared file or node cache before its eviction and persists the
// writer and mount so a retry after timeout or restart resumes the same work.
func (s *Store) BeginStorageFileRemoval(storage *Storage, row *ModelFile, nodeID uint, mount, token string) (*ModelFile, error) {
	return s.beginStorageFileRemoval(storage, row, nodeID, mount, token, row.Path)
}

// BeginNodeFileRemoval freezes a legacy relative path in the same update
// that withdraws the node's copy and records its deletion ID.
func (s *Store) BeginNodeFileRemoval(storage *Storage, row *ModelFile, mount, token, target string) (*ModelFile, error) {
	if (storage.Type != proto.StorageNFSCache && storage.Type != proto.StorageLocal) || row.NodeID == 0 || !filepath.IsAbs(target) {
		return nil, ErrStateChanged
	}
	return s.beginStorageFileRemoval(storage, row, row.NodeID, mount, token, target)
}

func (s *Store) beginStorageFileRemoval(storage *Storage, row *ModelFile, nodeID uint, mount, token, target string) (*ModelFile, error) {
	if (row.NodeID != 0 && row.NodeID != nodeID) || row.StorageID != storage.ID || nodeID == 0 || mount == "" || token == "" {
		return nil, ErrStateChanged
	}
	if row.State == proto.MFDeleting {
		if row.RemovalNodeID != nodeID || row.RemovalMount != mount || row.TransferID != token || row.Path != target {
			return nil, ErrStateChanged
		}
		return row, nil
	}
	// An uninstall takes the exclusive node reservation before its own
	// pending-operation check. Keep this pin until the intent is committed.
	release, ok := s.TryPinNodeCaches([]uint{nodeID})
	if !ok {
		return nil, ErrCacheDeletionPending
	}
	defer release()
	pending := *row
	pending.Path = target
	pending.State, pending.TransferID = proto.MFDeleting, token
	pending.RemovalNodeID, pending.RemovalMount = nodeID, mount
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// Set deletion and maintenance sweeps can remove a node without an
		// SSH uninstall. Verify the writer in the same transaction as the
		// intent so a shared copy cannot depend on an already deleted node.
		var writer Node
		if err := tx.Select("id").Take(&writer, nodeID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrStateChanged
			}
			return err
		}
		if err := checkEvictionStorageRevision(tx, storage); err != nil {
			return err
		}
		if err := checkEvictionRows(tx, []ModelFile{*row}); err != nil {
			return err
		}
		return checkedRemovalUpdate(tx.Model(&ModelFile{}).
			Where("id = ? AND path = ? AND state = ? AND COALESCE(transfer_id, '') = ?", row.ID, row.Path, row.State, row.TransferID).
			Updates(map[string]any{"path": pending.Path, "state": pending.State, "transfer_id": pending.TransferID, "removal_node_id": nodeID, "removal_mount": mount, "rate_bps": 0, "message": ErrCacheDeletionPending.Error()}))
	})
	if err != nil {
		return nil, err
	}
	s.publishModelFile(row.ID, pending.State)
	return &pending, nil
}

func checkedRemovalUpdate(res *gorm.DB) error {
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrStateChanged
	}
	return nil
}
