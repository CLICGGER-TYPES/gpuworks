package store

import (
	"context"
	"crypto/rand"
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
	return t.s.dropCommunityStages(ctx, func(tx *gorm.DB) *gorm.DB {
		return t.stages(tx, account).Where("idempotency_key = ?", id)
	})
}

func (s *Store) PruneCommunityStages(ctx context.Context) error {
	cutoff := time.Now().UTC()
	return s.dropCommunityStages(ctx, func(tx *gorm.DB) *gorm.DB {
		return acrossTenants(tx).db.Model(&CommunityOperation{}).
			Where("operation = ? AND expires_at <= ?", stageOperation, cutoff)
	})
}

func (s *Store) dropCommunityStages(ctx context.Context, scope func(*gorm.DB) *gorm.DB) error {
	var changed []uint
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ids []string
		if err := scope(tx).Distinct("object_id").Pluck("object_id", &ids).Error; err != nil || len(ids) == 0 {
			return err
		}
		if err := scope(tx).Delete(&CommunityOperation{}).Error; err != nil {
			return err
		}
		var err error
		changed, err = deleteCommunityReleasesTx(tx, func(q *gorm.DB) *gorm.DB {
			return q.Where("id IN ?", ids)
		})
		return err
	})
	if err == nil {
		for _, id := range changed {
			s.Bus.PublishChange(InferenceTemplateTopic, fmt.Sprint(id), "")
		}
	}
	return err
}
