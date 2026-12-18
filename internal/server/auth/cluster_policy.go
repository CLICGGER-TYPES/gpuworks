package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Who gets a new account when signing in through an unlinked external identity
// (server.yaml auth.external.provision, ADR 0085 decision 5).
const (
	ExternalProvisionAuto     = "auto"
	ExternalProvisionExisting = "existing"
)

// PolicySetting is server.yaml's auth section as the replicated database
// keeps it: one JSON object holding both sign-in policy choices.
type PolicySetting struct {
	LocalPassword     string `json:"local_password"`
	ExternalProvision string `json:"external_provision"`
}

// Normalized replaces empty values with the documented defaults.
func (p PolicySetting) Normalized() PolicySetting {
	if p.LocalPassword == "" {
		p.LocalPassword = LocalPasswordAll
	}
	if p.ExternalProvision == "" {
		p.ExternalProvision = ExternalProvisionAuto
	}
	return p
}

// Validate accepts the documented non-empty values.
func (p PolicySetting) Validate() error {
	switch p.LocalPassword {
	case LocalPasswordAll, LocalPasswordLocalAdmin:
	default:
		return fmt.Errorf("local_password %q is not one of %s, %s", p.LocalPassword, LocalPasswordAll, LocalPasswordLocalAdmin)
	}
	switch p.ExternalProvision {
	case ExternalProvisionAuto, ExternalProvisionExisting:
		return nil
	}
	return fmt.Errorf("external_provision %q is not one of %s, %s", p.ExternalProvision, ExternalProvisionAuto, ExternalProvisionExisting)
}

// EncodePolicySetting normalizes, validates and encodes p as JSON.
func EncodePolicySetting(p PolicySetting) (string, error) {
	p = p.Normalized()
	if err := p.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(p)
	return string(raw), err
}

// DecodePolicySetting reads the one shape the auth_policy row holds:
// both fields, nothing else, each a valid policy value.
func DecodePolicySetting(raw string) (PolicySetting, error) {
	if isNullJSON(raw) {
		return PolicySetting{}, errors.New("null is not an auth policy")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return PolicySetting{}, err
	}
	if len(fields) != 2 || fields["local_password"] == nil || fields["external_provision"] == nil {
		return PolicySetting{}, errors.New("auth_policy has exactly local_password and external_provision")
	}
	if isNullJSON(string(fields["local_password"])) || isNullJSON(string(fields["external_provision"])) {
		return PolicySetting{}, errors.New("auth_policy fields must be strings")
	}
	var p PolicySetting
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return PolicySetting{}, err
	}
	if err := p.Validate(); err != nil {
		return PolicySetting{}, err
	}
	return p, nil
}

// SessionPolicySetting is server.yaml's session_idle_timeout and
// session_max_lifetime as the replicated database keeps them: one JSON object
// holding both positive Go duration strings.
type SessionPolicySetting struct {
	IdleTimeout time.Duration
	MaxLifetime time.Duration
}

type sessionPolicyWire struct {
	IdleTimeout string `json:"idle_timeout"`
	MaxLifetime string `json:"max_lifetime"`
}

// Normalized supplies the documented defaults for non-positive durations.
func (p SessionPolicySetting) Normalized() SessionPolicySetting {
	n := (SessionPolicy{IdleTimeout: p.IdleTimeout, MaxLifetime: p.MaxLifetime}).Normalized()
	return SessionPolicySetting{IdleTimeout: n.IdleTimeout, MaxLifetime: n.MaxLifetime}
}

// EncodeSessionPolicySetting normalizes and encodes p as JSON duration strings.
func EncodeSessionPolicySetting(p SessionPolicySetting) (string, error) {
	p = p.Normalized()
	raw, err := json.Marshal(sessionPolicyWire{
		IdleTimeout: p.IdleTimeout.String(),
		MaxLifetime: p.MaxLifetime.String(),
	})
	return string(raw), err
}

// DecodeSessionPolicySetting reads the one shape the session_policy row holds:
// idle_timeout and max_lifetime, both positive Go duration strings.
func DecodeSessionPolicySetting(raw string) (SessionPolicySetting, error) {
	if isNullJSON(raw) {
		return SessionPolicySetting{}, errors.New("null is not a session policy")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return SessionPolicySetting{}, err
	}
	if len(fields) != 2 || fields["idle_timeout"] == nil || fields["max_lifetime"] == nil {
		return SessionPolicySetting{}, errors.New("session_policy has exactly idle_timeout and max_lifetime")
	}
	if isNullJSON(string(fields["idle_timeout"])) || isNullJSON(string(fields["max_lifetime"])) {
		return SessionPolicySetting{}, errors.New("session_policy fields must be duration strings")
	}
	var wire sessionPolicyWire
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return SessionPolicySetting{}, err
	}
	idle, err := time.ParseDuration(wire.IdleTimeout)
	if err != nil || idle <= 0 {
		return SessionPolicySetting{}, fmt.Errorf("idle_timeout %q must be a positive duration", wire.IdleTimeout)
	}
	maxLife, err := time.ParseDuration(wire.MaxLifetime)
	if err != nil || maxLife <= 0 {
		return SessionPolicySetting{}, fmt.Errorf("max_lifetime %q must be a positive duration", wire.MaxLifetime)
	}
	return SessionPolicySetting{IdleTimeout: idle, MaxLifetime: maxLife}, nil
}

func isNullJSON(raw string) bool {
	return bytes.Equal(bytes.TrimSpace([]byte(raw)), []byte("null"))
}
