package clustersettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// The settings rows, by key (store.SettingUpdateChannel and the others name
// the same rows; TestEveryReplicatedServerYAMLKeyIsFollowedOnAClusterMember
// holds them together).
const (
	keyUpdateChannel    = "update_channel"
	keyAutoCheckUpdates = "auto_check_updates"
	keyUsageReport      = "usage_report"
	keyOutboundPolicy   = "outbound_policy"
	keyAuthPolicy       = "auth_policy"
	keySessionPolicy    = "session_policy"
)

// OutboundPolicy is the outbound private-host policy of server.yaml as the
// replicated database keeps it: one JSON object, both fields, the host list
// never null.
//
// Ownership: platform.
type OutboundPolicy struct {
	RestrictPrivateHosts bool     `json:"restrict_private_hosts"`
	AllowPrivateHosts    []string `json:"allow_private_hosts"`
}

// AuthPolicy is server.yaml's auth section as the replicated database keeps
// it: one JSON object holding both sign-in policy choices.
//
// Ownership: platform.
type AuthPolicy struct {
	LocalPassword     string `json:"local_password"`
	ExternalProvision string `json:"external_provision"`
}

// SessionPolicy is server.yaml's session_idle_timeout and
// session_max_lifetime as the replicated database keeps them: one JSON object
// holding both positive Go duration strings.
//
// Ownership: platform.
type SessionPolicy struct {
	IdleTimeout time.Duration
	MaxLifetime time.Duration
}

// ValueError is a stored value that is not of its setting's type: a member
// keeps the value in effect rather than guess.
type ValueError struct {
	Key   string
	Cause error
}

func (e *ValueError) Error() string { return "setting " + e.Key + ": " + e.Cause.Error() }
func (e *ValueError) Unwrap() error { return e.Cause }

func encodeJSON[T any](v T) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

// encodeOutboundPolicy stores the host list as [] when it is nil.
func encodeOutboundPolicy(p OutboundPolicy) (string, error) {
	if p.AllowPrivateHosts == nil {
		p.AllowPrivateHosts = []string{}
	}
	return encodeJSON(p)
}

func isNull(raw string) bool { return bytes.Equal(bytes.TrimSpace([]byte(raw)), []byte("null")) }

// decodeUpdateChannel reads a JSON string without surrounding spaces.
func decodeUpdateChannel(raw string) (string, error) {
	var channel string
	if isNull(raw) {
		return "", &ValueError{keyUpdateChannel, errors.New("null is not a channel name")}
	}
	if err := json.Unmarshal([]byte(raw), &channel); err != nil {
		return "", &ValueError{keyUpdateChannel, err}
	}
	if channel != strings.TrimSpace(channel) {
		return "", &ValueError{keyUpdateChannel, fmt.Errorf("channel %q has surrounding spaces", channel)}
	}
	return channel, nil
}

// decodeSwitch reads exactly true or false.
func decodeSwitch(key string) func(raw string) (bool, error) {
	return func(raw string) (bool, error) {
		var on bool
		if isNull(raw) {
			return false, &ValueError{key, errors.New("null is not true or false")}
		}
		if err := json.Unmarshal([]byte(raw), &on); err != nil {
			return false, &ValueError{key, err}
		}
		return on, nil
	}
}

// decodeOutboundPolicy reads the one shape the row holds: both fields,
// nothing else. The host entries are normalized by whoever saves them.
func decodeOutboundPolicy(raw string) (OutboundPolicy, error) {
	fail := func(err error) (OutboundPolicy, error) { return OutboundPolicy{}, &ValueError{keyOutboundPolicy, err} }
	if isNull(raw) {
		return fail(errors.New("null is not an outbound policy"))
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return fail(err)
	}
	if len(fields) != 2 || fields["restrict_private_hosts"] == nil || fields["allow_private_hosts"] == nil {
		return fail(errors.New("an outbound policy has exactly restrict_private_hosts and allow_private_hosts"))
	}
	var policy OutboundPolicy
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		return fail(err)
	}
	if policy.AllowPrivateHosts == nil {
		return fail(errors.New("allow_private_hosts is not a list"))
	}
	return policy, nil
}

func normalizeAuthPolicy(p AuthPolicy) AuthPolicy {
	n := (auth.PolicySetting{LocalPassword: p.LocalPassword, ExternalProvision: p.ExternalProvision}).Normalized()
	return AuthPolicy{LocalPassword: n.LocalPassword, ExternalProvision: n.ExternalProvision}
}

func encodeAuthPolicy(p AuthPolicy) (string, error) {
	return auth.EncodePolicySetting(auth.PolicySetting{
		LocalPassword:     p.LocalPassword,
		ExternalProvision: p.ExternalProvision,
	})
}

func decodeAuthPolicy(raw string) (AuthPolicy, error) {
	p, err := auth.DecodePolicySetting(raw)
	if err != nil {
		return AuthPolicy{}, &ValueError{keyAuthPolicy, err}
	}
	return AuthPolicy{LocalPassword: p.LocalPassword, ExternalProvision: p.ExternalProvision}, nil
}

func normalizeSessionPolicy(p SessionPolicy) SessionPolicy {
	n := (auth.SessionPolicySetting{IdleTimeout: p.IdleTimeout, MaxLifetime: p.MaxLifetime}).Normalized()
	return SessionPolicy{IdleTimeout: n.IdleTimeout, MaxLifetime: n.MaxLifetime}
}

func encodeSessionPolicy(p SessionPolicy) (string, error) {
	return auth.EncodeSessionPolicySetting(auth.SessionPolicySetting{
		IdleTimeout: p.IdleTimeout,
		MaxLifetime: p.MaxLifetime,
	})
}

func decodeSessionPolicy(raw string) (SessionPolicy, error) {
	p, err := auth.DecodeSessionPolicySetting(raw)
	if err != nil {
		return SessionPolicy{}, &ValueError{keySessionPolicy, err}
	}
	return SessionPolicy{IdleTimeout: p.IdleTimeout, MaxLifetime: p.MaxLifetime}, nil
}
