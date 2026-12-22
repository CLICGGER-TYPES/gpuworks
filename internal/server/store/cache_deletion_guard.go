package store

import (
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// checkNoCacheDeletion runs inside the parent mutation transaction. Removing
// an unacknowledged deletion would allow a replacement to race its remote RPC.
func checkNoCacheDeletion(scope *gorm.DB) error {
	var count int64
	if err := scope.Model(&ModelFile{}).Where("state = ?", proto.MFDeleting).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return ErrCacheDeletionPending
	}
	return nil
}

// CheckNodeModelRemovalPending checks both local copies and the shared
// copies for which this node owes a removal confirmation. Callers hold the
// exclusive node cache reservation before checking and uninstalling.
func (s *Store) CheckNodeModelRemovalPending(nodeID uint) error {
	pending, err := pendingModelRemovalNodes(s.db, []uint{nodeID})
	if err != nil {
		return err
	}
	if len(pending) != 0 {
		return ErrCacheDeletionPending
	}
	return nil
}

func pendingModelRemovalNodes(tx *gorm.DB, ids []uint) ([]uint, error) {
	var local []uint
	if err := nodeRowsOf(tx.Model(&ModelFile{}), ids).Distinct("node_id").Where("state = ?", proto.MFDeleting).Pluck("node_id", &local).Error; err != nil {
		return nil, err
	}
	// Shared files have no node_id. Their writer still has to be available
	// to confirm the pending operation.
	var writers []uint
	if err := tx.Model(&ModelFile{}).Distinct("removal_node_id").Where("state = ? AND removal_node_id IN ?", proto.MFDeleting, ids).Pluck("removal_node_id", &writers).Error; err != nil {
		return nil, err
	}
	return append(local, writers...), nil
}

// Keep the effective directories and membership needed to finish deletion.
// Budget changes do not affect the identity of the operation or its bytes.
func checkCacheDeletionTargets(tx *gorm.DB, before, after Storage, oldTargets, newTargets []StorageNode) error {
	pending := func(column string) *gorm.DB {
		return tx.Model(&ModelFile{}).Select(column).Where("storage_id = ? AND state = ?", before.ID, proto.MFDeleting)
	}
	var nodes []Node
	if err := tx.Where("id IN (?) OR id IN (?)", pending("node_id"), pending("removal_node_id")).Find(&nodes).Error; err != nil {
		return err
	}
	for _, node := range nodes {
		labels, err := NodeLabels(node.Labels)
		if err != nil {
			return err
		}
		old, _ := effectiveStorage(before, oldTargets, node.ID, labels)
		next, applies := effectiveStorage(after, newTargets, node.ID, labels)
		if !applies || old.Path != next.Path || old.CachePath != next.CachePath || old.Existing != next.Existing || before.Type != after.Type || before.Export != after.Export {
			return ErrCacheDeletionPending
		}
	}
	return nil
}

// Labels can remove membership just as a storage selector edit can. Restrict
// these reads to storages with an outstanding deletion on this node.
func checkCacheDeletionLabels(tx *gorm.DB, nodeID uint, labels map[string]string) error {
	pendingStorages := tx.Model(&ModelFile{}).Select("storage_id").Where("(node_id = ? OR removal_node_id = ?) AND state = ?", nodeID, nodeID, proto.MFDeleting)
	var storages []Storage
	if err := tx.Where("id IN (?)", pendingStorages).Find(&storages).Error; err != nil || len(storages) == 0 {
		return err
	}
	var targets []StorageNode
	if err := tx.Where("storage_id IN (?)", pendingStorages).Find(&targets).Error; err != nil {
		return err
	}
	byStorage := map[uint][]StorageNode{}
	for _, target := range targets {
		byStorage[target.StorageID] = append(byStorage[target.StorageID], target)
	}
	for _, storage := range storages {
		if _, applies := effectiveStorage(storage, byStorage[storage.ID], nodeID, labels); !applies {
			return ErrCacheDeletionPending
		}
	}
	return nil
}
