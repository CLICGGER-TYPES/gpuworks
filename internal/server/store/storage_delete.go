package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// DeleteStorage removes the storage, its registrations and the models selected
// by the caller in one transaction. Physical files are left alone. Omitting
// modelIDs keeps model definitions, as storage deletion previously did.
func (s *Store) DeleteStorage(id uint, modelIDs ...uint) error {
	modelIDs = sortedUnique(modelIDs)
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var row Storage
		if err := acrossTenants(tx).db.First(&row, id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if row.IsDefault {
			return ErrStorageIsDefault
		}
		if len(s.modelFiles.deletingModels(id)) > 0 {
			return ErrCacheDeletionPending
		}
		if err := checkStorageIdle(tx, id, true); err != nil {
			return err
		}
		if len(modelIDs) > 0 {
			deleting := s.modelFiles.deletingModels(0)
			for _, modelID := range modelIDs {
				if deleting[modelID] {
					return ErrCacheDeletionPending
				}
			}
			var users []uint
			if err := acrossTenants(tx).db.Model(&Deployment{}).Where("model_id IN ?", modelIDs).Order("id").Pluck("id", &users).Error; err != nil {
				return err
			}
			if len(users) > 0 {
				return storageInUse(tx, StorageUserIDs{DeploymentIDs: users})
			}
			if err := checkNoCacheDeletion(acrossTenants(tx).db.Where("model_id IN ?", modelIDs)); err != nil {
				return err
			}
		}
		// A deployment that saved into the storage uses the default order now.
		if err := acrossTenants(tx).db.Model(&Deployment{}).Where("weight_storage_id = ?", id).Update("weight_storage_id", 0).Error; err != nil {
			return err
		}
		for _, entity := range []any{&ModelFile{}, &StorageNode{}, &StorageNodeState{}, &StorageCacheOperation{}} {
			if err := acrossTenants(tx).db.Where("storage_id = ?", id).Delete(entity).Error; err != nil {
				return err
			}
		}
		if len(modelIDs) > 0 {
			for _, entity := range []any{&ModelFile{}, &Profile{}} {
				if err := acrossTenants(tx).db.Where("model_id IN ?", modelIDs).Delete(entity).Error; err != nil {
					return err
				}
			}
			result := acrossTenants(tx).db.Where("id IN ?", modelIDs).Delete(&Model{})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(modelIDs)) {
				return fmt.Errorf("model cleanup deleted %d rows, expected %d", result.RowsAffected, len(modelIDs))
			}
		}
		return acrossTenants(tx).db.Delete(&Storage{}, id).Error
	})
	if err != nil {
		return err
	}
	s.publishStorage(id, "deleted")
	for _, modelID := range modelIDs {
		s.Bus.PublishChange("model", uintKey(modelID), "deleted")
	}
	return nil
}
