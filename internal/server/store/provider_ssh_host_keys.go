package store

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ProviderSSHHostKeyByInstance returns the trusted SSH host key pin recorded
// for (providerKind, externalID), or ErrNotFound if no key has been trusted
// yet.
func (s *Store) ProviderSSHHostKeyByInstance(providerKind, externalID string) (*ProviderSSHHostKey, error) {
	providerKind = strings.TrimSpace(providerKind)
	externalID = strings.TrimSpace(externalID)
	if providerKind == "" || externalID == "" {
		return nil, ErrNotFound
	}
	var row ProviderSSHHostKey
	err := s.reader().
		Where("provider_kind = ? AND external_id = ?", providerKind, externalID).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// TrustProviderSSHHostKey atomically records fingerprint for (providerKind,
// externalID) if no trusted pin exists yet, and returns the committed
// fingerprint. An existing pin is never overwritten: if a row already exists,
// created is false and committed holds the previously trusted fingerprint.
func (s *Store) TrustProviderSSHHostKey(providerKind, externalID, fingerprint, endpoint string) (committed string, created bool, err error) {
	providerKind = strings.TrimSpace(providerKind)
	externalID = strings.TrimSpace(externalID)
	fingerprint = strings.TrimSpace(fingerprint)
	endpoint = strings.TrimSpace(endpoint)
	if providerKind == "" || externalID == "" || fingerprint == "" {
		return "", false, fmt.Errorf("provider ssh host key requires provider kind, external id, and fingerprint")
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		row := ProviderSSHHostKey{
			ProviderKind: providerKind,
			ExternalID:   externalID,
			Fingerprint:  fingerprint,
			Endpoint:     endpoint,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			committed = fingerprint
			created = true
			return nil
		}
		var existing ProviderSSHHostKey
		if err := tx.Where("provider_kind = ? AND external_id = ?", providerKind, externalID).First(&existing).Error; err != nil {
			return err
		}
		committed = existing.Fingerprint
		created = false
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return committed, created, nil
}

// ProviderInstancesByKind lists all synced ProviderInstance rows belonging to
// provider accounts of the given kind.
func (s *Store) ProviderInstancesByKind(kind string) ([]ProviderInstance, error) {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return nil, nil
	}
	var rows []ProviderInstance
	err := s.reader().
		Joins("JOIN providers ON providers.id = provider_instances.provider_id").
		Where("providers.kind = ?", kind).
		Order("provider_instances.id asc").
		Find(&rows).Error
	return rows, err
}
