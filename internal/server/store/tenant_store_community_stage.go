package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// A short-lived lease, separate from the durable idempotency receipt, grants
// its owner one launch of a release which is NOT the visible template.
const stageOperation = "stage_deployment"

func (t *TenantStore) stageCommunityRelease(tx *gorm.DB, g marketstate.ImportGuard, rel CommunityRelease) (string, error) {
	now := time.Now().UTC()
	id := rand.Text()
	op := CommunityOperation{
		TenantID: t.id, OwnerAccountID: g.Account, Operation: stageOperation, ObjectID: fmt.Sprint(rel.ID),
		IdempotencyKey: id, RequestSHA: g.RequestSHA, Result: []byte("{}"), ConsumedAt: now, ExpiresAt: now.Add(15 * time.Minute),
	}
	return id, t.mark(tx).Create(&op).Error
}

func (t *TenantStore) stages(tx *gorm.DB, account uint) *gorm.DB {
	return t.mark(tx).Model(&CommunityOperation{}).Where("tenant_id = ?", t.id).Where("owner_account_id = ? AND operation = ?", account, stageOperation)
}

func (t *TenantStore) checkCommunityStage(tx *gorm.DB, account, release uint, stageID *string) error {
	q := t.stages(tx, account).Where("object_id = ? AND expires_at > ?", fmt.Sprint(release), time.Now().UTC())
	if stageID != nil {
		if *stageID == "" {
			return ErrNotFound
		}
		q = q.Where("idempotency_key = ?", *stageID)
	}
	var count int64
	if err := q.Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (t *TenantStore) consumeCommunityStage(tx *gorm.DB, account uint, id string) error {
	r := t.stages(tx, account).Where("idempotency_key = ? AND expires_at > ?", id, time.Now().UTC()).Delete(&CommunityOperation{})
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return ErrCommunityConflict
	}
	return nil
}

// Cancel is scoped to the caller. Expired leases are swept even if the
// browser disappeared. Never retire a current copy to discard a draft.
func (t *TenantStore) CancelCommunityStage(ctx context.Context, account uint, id string) error {
	return t.s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []CommunityOperation
		if err := t.stages(tx, account).Where("idempotency_key = ?", id).Find(&rows).Error; err != nil {
			return err
		}
		return dropCommunityStages(tx, rows)
	})
}

func (s *Store) PruneCommunityStages(ctx context.Context) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []CommunityOperation
		if err := acrossTenants(tx).db.Where("operation = ? AND expires_at <= ?", stageOperation, time.Now().UTC()).Find(&rows).Error; err != nil {
			return err
		}
		return dropCommunityStages(tx, rows)
	})
}

func dropCommunityStages(tx *gorm.DB, rows []CommunityOperation) error {
	for _, op := range rows {
		if err := acrossTenants(tx).db.Delete(&op).Error; err != nil {
			return err
		}
		var rel CommunityRelease
		err := tx.Where("id = ?", op.ObjectID).Take(&rel).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		var copy CommunityCopy
		if err := tx.Where("copy_id = ?", rel.CopyID).Take(&copy).Error; err != nil {
			return err
		}
		if copy.CurrentLocalReleaseID != nil && *copy.CurrentLocalReleaseID == rel.ID {
			continue
		}
		keep, _, err := communityPins(tx, rel)
		if err != nil {
			return err
		}
		if keep {
			continue
		}
		if err := deleteCommunityRelease(tx, rel); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&CommunityRelease{}).Where("copy_id = ?", rel.CopyID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			if err := deleteEmptyCommunityCopy(tx, rel); err != nil {
				return err
			}
		}
	}
	return nil
}
