package store

import (
	"encoding/json"
	"errors"
)

// ContainerResourcePolicy is the site default container limit per card
// (ADR 0121), the value of SettingContainerResources. A launch that neither
// its deployment nor its template limits gets the default times its cards
// (at least one). Zero sets no default; it is a default, not a ceiling.
type ContainerResourcePolicy struct {
	CPUPerCardMillis   int64 `json:"cpu_per_card_millis"`
	MemoryPerCardBytes int64 `json:"memory_per_card_bytes"`
}

const containerResourcesShape = "container_resources must be a JSON object whose cpu_per_card_millis and memory_per_card_bytes are whole numbers"

// ContainerResourcePolicy returns the site default; a missing or refused
// value is no default.
func (s *Store) ContainerResourcePolicy() ContainerResourcePolicy {
	var policy ContainerResourcePolicy
	if raw := s.GetSetting(SettingContainerResources); raw != "" {
		policy, _ = decodeContainerResourcePolicy(raw)
	}
	return policy
}

// decodeContainerResourcePolicy reads a container_resources value; what it
// refuses reads as no default.
func decodeContainerResourcePolicy(raw string) (ContainerResourcePolicy, error) {
	var policy ContainerResourcePolicy
	if isJSONNull(raw) || json.Unmarshal([]byte(raw), &policy) != nil {
		return ContainerResourcePolicy{}, errors.New(containerResourcesShape)
	}
	if err := policy.check(); err != nil {
		return ContainerResourcePolicy{}, err
	}
	return policy, nil
}

func (p ContainerResourcePolicy) check() error {
	if p.CPUPerCardMillis < 0 || p.MemoryPerCardBytes < 0 {
		return errors.New("cpu_per_card_millis and memory_per_card_bytes must be non-negative")
	}
	return nil
}

// SetContainerResourcePolicy replaces the site default.
func (s *Store) SetContainerResourcePolicy(policy ContainerResourcePolicy) error {
	if err := policy.check(); err != nil {
		return InvalidSettingError(SettingContainerResources, err)
	}
	b, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return s.SetSetting(SettingContainerResources, string(b))
}
