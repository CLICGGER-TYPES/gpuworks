package store

import (
	"encoding/json"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// StoragePolicy holds the platform-wide storage settings.
type StoragePolicy = materialmodel.StoragePolicy

// DefaultReserveFreeBytes is the reserve when the policy does not set one.
func DefaultReserveFreeBytes(diskTotal int64) int64 {
	return materialmodel.DefaultReserveFreeBytes(diskTotal)
}

// StoragePolicy returns the current policy; a missing or corrupt value is the
// zero policy.
func (s *Store) StoragePolicy() StoragePolicy {
	var policy StoragePolicy
	if raw := s.GetSetting(SettingStoragePolicy); raw != "" {
		policy, _ = decodeStoragePolicy(raw)
	}
	return policy
}

// decodeStoragePolicy reads a storage_policy value; what it refuses reads as
// the zero policy.
func decodeStoragePolicy(raw string) (StoragePolicy, error) {
	var policy StoragePolicy
	if isJSONNull(raw) || json.Unmarshal([]byte(raw), &policy) != nil {
		return StoragePolicy{}, errors.New("storage_policy must be a JSON object whose reserve_free_bytes is a whole number of bytes")
	}
	if policy.ReserveFreeBytes < 0 {
		return StoragePolicy{}, errors.New("reserve_free_bytes must be non-negative")
	}
	return policy, nil
}

// SetStoragePolicy replaces the policy.
func (s *Store) SetStoragePolicy(policy StoragePolicy) error {
	if policy.ReserveFreeBytes < 0 {
		return errors.New("reserve_free_bytes must be non-negative")
	}
	b, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return s.SetSetting(SettingStoragePolicy, string(b))
}
