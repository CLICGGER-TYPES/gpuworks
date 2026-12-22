package store

import (
	"errors"
	"path/filepath"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// ReassignRegisteredModelFile corrects the storage of one legacy absolute
// path after the agent has verified it inside the destination. Keep the row
// ID and its metadata: changing ownership must not touch disk or other copies.
func (s *Store) ReassignRegisteredModelFile(dest FileRef, source uint, path string) error {
	if source == dest.StorageID || !filepath.IsAbs(path) || dest.NodeID == 0 {
		return ErrStateChanged
	}
	for _, storageID := range []uint{source, dest.StorageID} {
		release, err := s.modelFiles.acquire(FileRef{ModelID: dest.ModelID, StorageID: storageID, NodeID: dest.NodeID}, false)
		if err != nil {
			return err
		}
		defer release()
	}
	var moved ModelFile
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := checkUnregisteredModelDirectory(tx, dest, path); err != nil {
			return err
		}
		origin := FileRef{ModelID: dest.ModelID, NodeID: dest.NodeID, StorageID: source}
		if err := refQuery(tx, origin).First(&moved).Error; err != nil {
			return err
		}
		if moved.Path != path || !proto.ModelFileStateReady(moved.State) || moved.Acquisition != proto.ModelAcquireRegistered {
			return ErrStateChanged
		}
		var state StorageNodeState
		if err := tx.Where("storage_id = ? AND node_id = ?", source, dest.NodeID).First(&state).Error; err != nil {
			return err
		}
		if !filepath.IsAbs(state.Path) || StoragePathWithin(state.Path, path) {
			return ErrStateChanged
		}
		var count int64
		if err := tx.Model(&Storage{}).Where("id IN ? AND type = ?", []uint{source, dest.StorageID}, proto.StorageLocal).Count(&count).Error; err != nil {
			return err
		}
		if count != 2 {
			return ErrStateChanged
		}
		if err := refQuery(tx, dest).First(&ModelFile{}).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			if err != nil {
				return err
			}
			return ErrStateChanged
		}
		if err := checkEvictionRows(tx, []ModelFile{moved}); err != nil {
			return err
		}
		return tx.Model(&moved).Update("storage_id", dest.StorageID).Error
	})
	if err == nil {
		s.publishModelFile(moved.ID, "registered")
	}
	return err
}
