package store

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

func prepareAPIKey(name string, userID uint) (string, *APIKey, error) {
	full, prefix := auth.NewAPIKey()
	hash, err := auth.HashPassword(full)
	if err != nil {
		return "", nil, err
	}
	if prefix == "" {
		return "", nil, errors.New("api key prefix is empty")
	}
	return full, &APIKey{TenantID: DefaultTenantID, Name: name, Prefix: prefix, Hash: hash, UserID: userID}, nil
}

// insertAPIKey writes k, a key without an owner and so the default tenant's
// (ADR 0099 decision 1), through that tenant's handle.
func insertAPIKey(tx *gorm.DB, k *APIKey) error {
	if err := markTenant(tx, k.TenantID).Create(k).Error; err != nil {
		return err
	}
	return saveUnpublishedNotification(tx, CommittedNotification{RequestKey: apiKeyNotifyKey(k.Prefix), ResourceID: k.Prefix, Topic: "apikey", Reason: "created"})
}

// EnsureDefaultAPIKey creates a default only when the serialized transaction
// still observes an empty key set, in every tenant. Existing configuration is
// a read-only no-op.
// Unknown commit outcomes return no creation fact and must not be blindly replayed.
func (s *Store) EnsureDefaultAPIKey() (bool, error) {
	has, err := s.HasAnyAPIKeyContext(context.Background())
	if err != nil || has {
		return false, err
	}
	_, k, err := prepareAPIKey("default", 0)
	if err != nil {
		return false, err
	}
	created := false
	err = s.withBusinessWriteTx(context.Background(), func(tx *gorm.DB) error {
		var count int64
		if err := acrossTenants(tx).db.Model(&APIKey{}).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return nil
		}
		if err := insertAPIKey(tx, k); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if created && s.Bus != nil {
		_ = s.publishOwnedNotification(apiKeyNotifyKey(k.Prefix), k.TenantID)
	}
	return created, nil
}
