package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

var (
	ErrCopyRevision    = marketstate.ErrRevision
	ErrCopyIdempotency = marketstate.ErrIdempotency
)

// CopyMutation identifies a management request. Clone and delete use
// separate idempotency scopes and never consume an import preview ticket.
type CopyMutation struct {
	Account     uint
	CopyID, Key string
	Revision    int64
	Delete      bool
}

type CopyResult struct {
	TemplateID uint   `json:"template_id"`
	SpecName   string `json:"spec_name"`
}

func (a CopyMutation) operation() string {
	if a.Delete {
		return "delete"
	}
	return "clone"
}

func (a CopyMutation) fingerprint() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(a.Revision))))
}

// CurrentCommunitySpec resolves both the catalog identity and the pointer.
// A historical spec is retained for pinned launches, never a new selection.
func (s *Store) CurrentCommunitySpec(ctx context.Context, modelID, name string) (*CommunityRelease, error) {
	var release CommunityRelease
	err := s.communityPointers(ctx).Select("r.*").Where("m.model_id = ? AND r.local_spec_name = ?", modelID, name).Take(&release).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &release, err
}

// A native package is not the signed transfer archive. Never let a digest
// download repackage one (even an old version without a current pointer).
func (s *Store) IsCommunityPackage(ctx context.Context, digest string) (bool, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&CommunityRelease{}).Where("package_digest = ?", digest).Count(&n).Error
	return n != 0, err
}

func currentCopy(tx *gorm.DB, a CopyMutation) (CommunityRelease, error) {
	var rel CommunityRelease
	var copy CommunityCopy
	err := tx.Where("copy_id = ?", a.CopyID).Take(&copy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && copy.CurrentLocalReleaseID == nil {
		return rel, ErrNotFound
	}
	if err != nil {
		return rel, err
	}
	if copy.Revision != a.Revision {
		return rel, marketstate.ErrRevision
	}
	err = tx.Where("copy_id = ? AND id = ? AND template_id = ?", a.CopyID, *copy.CurrentLocalReleaseID, copy.TemplateID).Take(&rel).Error
	return rel, err
}

// Resolve a retry before preparing files. Repeat the lookup and the revision
// check inside the transaction so concurrent retries can only insert once.
func (t *TenantStore) PrepareCommunityMutation(ctx context.Context, a CopyMutation) (*CopyResult, CommunityRelease, error) {
	tx := t.s.db.WithContext(ctx)
	old, err := t.copyRetry(tx, a)
	if err != nil || old != nil {
		return old, CommunityRelease{}, err
	}
	rel, err := currentCopy(tx, a)
	return nil, rel, err
}

func (t *TenantStore) copyRetry(tx *gorm.DB, a CopyMutation) (*CopyResult, error) {
	if a.Account == 0 || a.Key == "" || a.CopyID == "" || a.Revision <= 0 {
		return nil, ErrNotFound
	}
	var op CommunityOperation
	err := t.mark(tx).Where("expires_at > ?", time.Now().UTC()).Where("tenant_id = ?", t.id).Where("owner_account_id = ? AND operation = ? AND object_id = ? AND idempotency_key = ?", a.Account, a.operation(), a.CopyID, a.Key).Take(&op).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if op.RequestSHA != a.fingerprint() {
		return nil, marketstate.ErrIdempotency
	}
	var out CopyResult
	if err = json.Unmarshal(op.Result, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CommitCommunityMutation publishes a private model or retires the visible
// pointer and records its response in the same transaction.
func (t *TenantStore) CommitCommunityMutation(ctx context.Context, a CopyMutation, clone *InferenceModel) (CopyResult, error) {
	var out CopyResult
	var changed uint
	var owner TenantID // of changed: the clone is the caller's, the copy the platform's
	err := t.s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		old, err := t.copyRetry(tx, a)
		if err != nil {
			return err
		}
		if old != nil {
			out = *old
			return nil
		}
		rel, err := currentCopy(tx, a)
		if err != nil {
			return err
		}
		if a.Delete {
			if err = retireCommunityCopy(tx, rel); err != nil {
				return err
			}
			changed = rel.TemplateID
		} else {
			if clone == nil || len(clone.Specs) != 1 || clone.Specs[0].Name != rel.OriginalSpecName {
				return ErrCommunityConflict
			}
			out, err = t.insertDerived(tx, a.Account, *clone, PrivateOrigin{LocalReleaseID: rel.ID})
			if err != nil {
				return err
			}
			changed, owner = out.TemplateID, t.id
		}
		result, err := json.Marshal(out)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := t.mark(tx).Where("tenant_id = ?", t.id).Where("operation = ? AND expires_at <= ?", a.operation(), now).Delete(&CommunityOperation{}).Error; err != nil {
			return err
		}
		return t.mark(tx).Create(&CommunityOperation{TenantID: t.id, OwnerAccountID: a.Account, Operation: a.operation(), ObjectID: a.CopyID, IdempotencyKey: a.Key, RequestSHA: a.fingerprint(), Result: result, ConsumedAt: now, ExpiresAt: now.Add(24 * time.Hour)}).Error
	})
	if err == nil && changed != 0 {
		t.s.publishTemplate(owner, changed)
	}
	return out, err
}
