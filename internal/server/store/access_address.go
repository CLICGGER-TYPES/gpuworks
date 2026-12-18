package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// AccessAddress is the replicated platform access address setting (ADR 0153
// decision 1). An absent row means "unset".
// Ownership: platform.
type AccessAddress struct {
	URL string `json:"url"`
}

func decodeAccessAddress(raw string) (AccessAddress, error) {
	if isJSONNull(raw) {
		return AccessAddress{}, errors.New("access_address must be a JSON object")
	}
	var value AccessAddress
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return AccessAddress{}, fmt.Errorf("access_address must be a JSON object: %w", err)
	}
	value.URL = strings.TrimSpace(value.URL)
	return value, nil
}

// ReadAccessAddress returns the saved platform access address and whether one
// is set. A missing setting row returns (AccessAddress{}, false, nil).
func (s *Store) ReadAccessAddress() (AccessAddress, bool, error) {
	raw, err := s.LookupSetting(SettingAccessAddress)
	if err != nil {
		return AccessAddress{}, false, fmt.Errorf("read access address: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return AccessAddress{}, false, nil
	}
	value, err := decodeAccessAddress(raw)
	if err != nil {
		return AccessAddress{}, false, InvalidSettingError(SettingAccessAddress, err)
	}
	if value.URL == "" {
		return AccessAddress{}, false, nil
	}
	return value, true, nil
}

// AccessAddress returns the current access address URL, or "" when unset or
// unreadable.
func (s *Store) AccessAddress() string {
	v, ok, err := s.ReadAccessAddress()
	if err != nil || !ok {
		return ""
	}
	return v.URL
}

// SetAccessAddress stores the platform access address inside a replicated
// business write transaction. When rewriteEntries is non-nil it runs in the
// same transaction so setting and Kubernetes/Slurm entry updates commit or
// roll back together (ADR 0153 decision 9).
func (s *Store) SetAccessAddress(ctx context.Context, rawURL string, rewriteEntries func(tx *gorm.DB) error) error {
	raw, err := json.Marshal(AccessAddress{URL: strings.TrimSpace(rawURL)})
	if err != nil {
		return err
	}
	if err := s.withBusinessWriteTx(ctx, func(tx *gorm.DB) error {
		if err := saveBusinessSetting(tx, SettingAccessAddress, string(raw)); err != nil {
			return err
		}
		if rewriteEntries != nil {
			return rewriteEntries(tx)
		}
		return nil
	}); err != nil {
		return err
	}
	if s.Bus != nil {
		s.Bus.PublishChange("setting", string(SettingAccessAddress), "updated")
	}
	return nil
}

// ClearAccessAddress removes the platform access address setting row inside a
// replicated business write transaction.
func (s *Store) ClearAccessAddress(ctx context.Context) error {
	if err := s.withBusinessWriteTx(ctx, func(tx *gorm.DB) error {
		if err := tx.Where("key = ?", string(SettingAccessAddress)).Delete(&Setting{}).Error; err != nil {
			return err
		}
		return saveUnpublishedNotification(tx, CommittedNotification{
			RequestKey: settingNotifyKey(string(SettingAccessAddress)), ResourceID: string(SettingAccessAddress), Topic: "setting", Reason: "deleted",
		})
	}); err != nil {
		return err
	}
	if s.Bus != nil {
		s.Bus.PublishChange("setting", string(SettingAccessAddress), "deleted")
	}
	return nil
}

// NodeServerURLRow is a narrow projection of a node's stored server_url and
// connect mode for access-address checks and convergence pagination.
type NodeServerURLRow struct {
	UUID        string
	Name        string
	ServerURL   string
	ConnectMode string
}

// ListNodeServerURLs returns the narrow (uuid, name, server_url, connect_mode)
// projection of all nodes without loading full node/GPU rows.
func (s *Store) ListNodeServerURLs() ([]NodeServerURLRow, error) {
	var rows []NodeServerURLRow
	err := s.db.Model(&Node{}).
		Select("uuid, name, server_url, connect_mode").
		Order("id ASC").
		Scan(&rows).Error
	return rows, err
}
