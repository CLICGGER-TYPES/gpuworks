package api

import (
	"context"
	"encoding/json"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// AuthSessionSettings is the server's optional live auth and session duration
// policy. On a control plane cluster it reads the replicated settings; on a
// single server it reads server.yaml's values. Static callers without Server
// continue using the SessionPolicy passed to Router.
type AuthSessionSettings interface {
	AuthLocalPassword() string
	AuthExternalProvision() string
	SessionDurations() (idleTimeout, maxLifetime time.Duration)
}

// AuthSessionPolicyManager saves auth_policy and session_policy through the
// server's live settings (replicated DB on a cluster member, server.yaml on a
// single server), which record the change as a's.
type AuthSessionPolicyManager interface {
	SetAuthPolicy(ctx context.Context, a store.Audit, localPassword, externalProvision string) error
	SetSessionPolicy(ctx context.Context, a store.Audit, idleTimeout, maxLifetime time.Duration) error
}

func (a *apiHandlers) currentSessionPolicy() auth.SessionPolicy {
	policy := a.sessionPolicy
	if settings, ok := a.d.Server.(AuthSessionSettings); ok {
		if lp := settings.AuthLocalPassword(); lp != "" {
			policy.LocalPassword = lp
		}
		idle, maxLife := settings.SessionDurations()
		if idle > 0 {
			policy.IdleTimeout = idle
		}
		if maxLife > 0 {
			policy.MaxLifetime = maxLife
		}
	}
	return policy.Normalized()
}

// overlayAuthSessionSettings puts the live auth_policy and session_policy into
// GET /api/v1/settings so a single server always reports its effective
// server.yaml values instead of omitting them or returning stale rows from a
// restored database.
func (a *apiHandlers) overlayAuthSessionSettings(out map[string]json.RawMessage) {
	settings, ok := a.d.Server.(AuthSessionSettings)
	if !ok {
		return
	}
	if raw, err := auth.EncodePolicySetting(auth.PolicySetting{
		LocalPassword:     settings.AuthLocalPassword(),
		ExternalProvision: settings.AuthExternalProvision(),
	}); err == nil {
		out[store.SettingAuthPolicy.String()] = json.RawMessage(raw)
	}
	idle, maxLife := settings.SessionDurations()
	if raw, err := auth.EncodeSessionPolicySetting(auth.SessionPolicySetting{
		IdleTimeout: idle,
		MaxLifetime: maxLife,
	}); err == nil {
		out[store.SettingSessionPolicy.String()] = json.RawMessage(raw)
	}
}

// authSessionSettingSaves are the settings that are not an ordinary row, by key,
// and how each is saved from its JSON body. A key added here needs a case of
// its own in auditCases: its event is recorded where it is stored.
var authSessionSettingSaves = map[store.SettingKey]func(context.Context, AuthSessionPolicyManager, store.Audit, []byte) error{
	store.SettingAuthPolicy: func(ctx context.Context, mgr AuthSessionPolicyManager, by store.Audit, body []byte) error {
		p, err := auth.DecodePolicySetting(string(body))
		if err != nil {
			return err
		}
		return mgr.SetAuthPolicy(ctx, by, p.LocalPassword, p.ExternalProvision)
	},
	store.SettingSessionPolicy: func(ctx context.Context, mgr AuthSessionPolicyManager, by store.Audit, body []byte) error {
		p, err := auth.DecodeSessionPolicySetting(string(body))
		if err != nil {
			return err
		}
		return mgr.SetSessionPolicy(ctx, by, p.IdleTimeout, p.MaxLifetime)
	},
}

// saveAuthOrSessionSetting routes auth_policy and session_policy saves through
// the server's live settings when wired so the saving cluster member enforces
// the change immediately and a single server persists it to server.yaml.
func (a *apiHandlers) saveAuthOrSessionSetting(ctx context.Context, by store.Audit, key store.SettingKey, body []byte) (handled bool, err error) {
	mgr, ok := a.d.Server.(AuthSessionPolicyManager)
	save, special := authSessionSettingSaves[key]
	if !ok || !special {
		return false, nil
	}
	return true, save(ctx, mgr, by, body)
}
