package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"
)

// PrivateOrigin links an owner-scoped editable spec to the immutable original.
// Ownership: tenant.
type PrivateOrigin struct {
	TenantID       TenantID `gorm:"primaryKey"`
	OwnerAccountID uint     `gorm:"primaryKey"`
	PrivateID      uint     `gorm:"primaryKey"`
	ParentID       *uint
	LocalReleaseID uint
	ConfigSHA      string
	Remediation    []byte
}

// DeploymentOrigin freezes the effective configuration and artifact references
// at creation. Its deployment can subsequently move to deleted_deployments.
// Ownership: tenant.
type DeploymentOrigin struct {
	TenantID           TenantID `gorm:"primaryKey"`
	DeploymentID       uint     `gorm:"primaryKey"`
	OwnerAccountID     uint
	CopyID             string
	LocalReleaseID     uint
	PrivateID          *uint
	EffectiveConfigSHA string
	EffectiveParams    []byte // deploy.LaunchConfig at creation
	ArtifactRefs       []byte // DeploymentArtifacts
}

// CommunityOperation records a bounded idempotency result and the hash of
// a consumed ticket. Neither field stores reusable bearer credentials.
// Ownership: tenant.
type CommunityOperation struct {
	TenantID       TenantID `gorm:"primaryKey"`
	OwnerAccountID uint     `gorm:"primaryKey"`
	Operation      string   `gorm:"primaryKey"`
	ObjectID       string   `gorm:"primaryKey"`
	IdempotencyKey string   `gorm:"primaryKey"`
	RequestSHA     string
	TicketHash     *string
	Result         []byte
	ConsumedAt     time.Time
	ExpiresAt      time.Time
}

func (t *TenantStore) PrivateOrigin(ownerID, privateID uint) (*PrivateOrigin, error) {
	var row PrivateOrigin
	err := t.reader().Where("tenant_id = ?", t.id).
		Where("owner_account_id = ? AND private_id = ?", ownerID, privateID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (t *TenantStore) DeploymentOrigin(ownerID, deploymentID uint) (*DeploymentOrigin, error) {
	var row DeploymentOrigin
	err := t.reader().Where("tenant_id = ?", t.id).
		Where("owner_account_id = ? AND deployment_id = ?", ownerID, deploymentID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// CommunityReferences restricts impact queries to the authenticated owner.
func (t *TenantStore) CommunityReferences(ctx context.Context, owner uint, localIDs []uint) (private, deployments []uint, err error) {
	if owner == 0 {
		return nil, nil, errors.New("community references require an owner")
	}
	for ids := range slices.Chunk(localIDs, 200) {
		lookup := func(model any, column string, out *[]uint) error {
			var rows []uint
			if err := t.reader().WithContext(ctx).Model(model).Where("tenant_id = ?", t.id).
				Where("owner_account_id = ? AND local_release_id IN ?", owner, ids).Pluck(column, &rows).Error; err != nil {
				return err
			}
			*out = append(*out, rows...)
			return nil
		}
		if err = lookup(&PrivateOrigin{}, "private_id", &private); err != nil {
			return nil, nil, err
		}
		if err = lookup(&DeploymentOrigin{}, "deployment_id", &deployments); err != nil {
			return nil, nil, err
		}
	}
	slices.Sort(private)
	slices.Sort(deployments)
	return private, deployments, nil
}
