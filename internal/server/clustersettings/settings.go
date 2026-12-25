// Package clustersettings keeps, on a member of a control plane cluster, the
// business settings a single server reads from its server.yaml: the update
// channel, the automatic update checks, the usage report, the outbound
// private-host policy, the sign-in auth policy and the management session
// durations (ADR 0120 decision 6). The cluster holds them in the replicated
// database, one settings row each, read and followed as replicated settings
// (package replicated), so whichever member serves business acts on the same
// values; the member's server.yaml values only seed a row the cluster does not
// have yet, and a difference from them is logged once at start.
package clustersettings

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// writeTimeout bounds one save. The console's setters carry no context of
// their own; a member that cannot commit within it answers with the error.
const writeTimeout = 15 * time.Second

// Values are the settings in effect.
type Values struct {
	// UpdateChannel is update_channel; "" follows the build's.
	UpdateChannel    string
	AutoCheckUpdates bool
	UsageReport      bool
	Outbound         OutboundPolicy
	Auth             AuthPolicy
	Session          SessionPolicy
}

// Settings are one member's view of the replicated server.yaml settings.
type Settings struct {
	channel   *replicated.Setting[string]
	autoCheck *replicated.Setting[bool]
	usage     *replicated.Setting[bool]
	outbound  *replicated.Setting[OutboundPolicy]
	auth      *replicated.Setting[AuthPolicy]
	session   *replicated.Setting[SessionPolicy]
}

// New adds the replicated server.yaml settings to g, each falling back to and
// seeded from this member's server.yaml (local), reads them once and logs one
// Warn when a row differs from server.yaml, naming the settings (not their
// values). A read that fails leaves server.yaml's value of that setting in
// effect until a read succeeds.
func New(g *replicated.Group, rows replicated.Rows, local Values, log *slog.Logger) *Settings {
	local.Outbound = normalized(local.Outbound)
	local.Auth = normalizeAuthPolicy(local.Auth)
	local.Session = normalizeSessionPolicy(local.Session)
	s := &Settings{}
	s.channel, _ = replicated.New(g, rows, replicated.Spec[string]{Key: keyUpdateChannel, Fallback: local.UpdateChannel, Seed: true,
		Codec: replicated.Codec[string]{Decode: decodeUpdateChannel, Encode: encodeJSON[string]}})
	s.autoCheck, _ = replicated.New(g, rows, replicated.Spec[bool]{Key: keyAutoCheckUpdates, Fallback: local.AutoCheckUpdates, Seed: true,
		Codec: replicated.Codec[bool]{Decode: decodeSwitch(keyAutoCheckUpdates), Encode: encodeJSON[bool]}})
	s.usage, _ = replicated.New(g, rows, replicated.Spec[bool]{Key: keyUsageReport, Fallback: local.UsageReport, Seed: true,
		Codec: replicated.Codec[bool]{Decode: decodeSwitch(keyUsageReport), Encode: encodeJSON[bool]}})
	s.outbound, _ = replicated.New(g, rows, replicated.Spec[OutboundPolicy]{Key: keyOutboundPolicy, Fallback: local.Outbound, Seed: true,
		Codec: replicated.Codec[OutboundPolicy]{Decode: decodeOutboundPolicy, Encode: encodeOutboundPolicy}})
	s.auth, _ = replicated.New(g, rows, replicated.Spec[AuthPolicy]{Key: keyAuthPolicy, Fallback: local.Auth, Seed: true,
		Codec: replicated.Codec[AuthPolicy]{Decode: decodeAuthPolicy, Encode: encodeAuthPolicy}})
	s.session, _ = replicated.New(g, rows, replicated.Spec[SessionPolicy]{Key: keySessionPolicy, Fallback: local.Session, Seed: true,
		Codec: replicated.Codec[SessionPolicy]{Decode: decodeSessionPolicy, Encode: encodeSessionPolicy}})
	if differ := s.differFrom(local); len(differ) > 0 {
		log.Warn("server.yaml settings differ from the cluster's; the cluster's apply on this member and server.yaml's are ignored",
			"settings", differ)
	}
	return s
}

// Current is the values in effect: each row the cluster has, else this
// member's server.yaml value.
func (s *Settings) Current() Values {
	v := Values{
		UpdateChannel: s.channel.Get(), AutoCheckUpdates: s.autoCheck.Get(), UsageReport: s.usage.Get(),
		Outbound: s.outbound.Get(), Auth: s.auth.Get(), Session: s.session.Get(),
	}
	v.Outbound.AllowPrivateHosts = slices.Clone(v.Outbound.AllowPrivateHosts)
	return v
}

// PrivateHosts is the exception list the outbound transport enforces under
// the policy in effect (serverconfig.EffectiveOutboundPrivateHosts).
func (s *Settings) PrivateHosts() []string {
	policy := s.outbound.Get()
	return serverconfig.EffectiveOutboundPrivateHosts(policy.RestrictPrivateHosts, policy.AllowPrivateHosts)
}

// SetUpdateChannel saves the channel for the whole cluster.
func (s *Settings) SetUpdateChannel(channel string) error {
	return save(s.channel, channel)
}

// SetAutoCheckUpdates saves the automatic update checks for the cluster.
func (s *Settings) SetAutoCheckUpdates(on bool) error {
	return save(s.autoCheck, on)
}

// SetUsageReport saves the usage report switch for the cluster.
func (s *Settings) SetUsageReport(on bool) error {
	return save(s.usage, on)
}

// ReplaceOutbound saves next for the cluster when the policy in effect has
// the revision the client read (serverconfig.OutboundPolicyRevision), and
// returns replicated.ErrChanged otherwise.
func (s *Settings) ReplaceOutbound(next OutboundPolicy, revision string) error {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	return s.outbound.Replace(ctx, normalized(next), func(current OutboundPolicy) bool {
		return serverconfig.OutboundPolicyRevision(current.RestrictPrivateHosts, current.AllowPrivateHosts) == revision
	})
}

// SetAuthPolicy validates and saves the sign-in policy for the whole cluster
// through write.
func (s *Settings) SetAuthPolicy(ctx context.Context, p AuthPolicy, write replicated.Write) error {
	return s.auth.SaveThrough(ctx, normalizeAuthPolicy(p), write)
}

// SetSessionPolicy validates and saves the management session deadlines for
// the whole cluster through write.
func (s *Settings) SetSessionPolicy(ctx context.Context, p SessionPolicy, write replicated.Write) error {
	if p.IdleTimeout <= 0 || p.MaxLifetime <= 0 {
		return &ValueError{keySessionPolicy, errors.New("idle_timeout and max_lifetime must be positive")}
	}
	return s.session.SaveThrough(ctx, p, write)
}

func save[T any](setting *replicated.Setting[T], v T) error {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	return setting.Save(ctx, v)
}

// differFrom names the rows whose value is not local's.
func (s *Settings) differFrom(local Values) []string {
	var out []string
	if v, found := s.channel.Stored(); found && v != local.UpdateChannel {
		out = append(out, keyUpdateChannel)
	}
	if v, found := s.autoCheck.Stored(); found && v != local.AutoCheckUpdates {
		out = append(out, keyAutoCheckUpdates)
	}
	if v, found := s.usage.Stored(); found && v != local.UsageReport {
		out = append(out, keyUsageReport)
	}
	if v, found := s.outbound.Stored(); found && (v.RestrictPrivateHosts != local.Outbound.RestrictPrivateHosts ||
		!slices.Equal(v.AllowPrivateHosts, local.Outbound.AllowPrivateHosts)) {
		out = append(out, keyOutboundPolicy)
	}
	if v, found := s.auth.Stored(); found && v != local.Auth {
		out = append(out, keyAuthPolicy)
	}
	if v, found := s.session.Stored(); found && v != local.Session {
		out = append(out, keySessionPolicy)
	}
	return out
}

// normalized is a policy as it is saved: the host list normalized, never nil.
// A list that does not normalize is kept as it is; the outbound transport
// matches it entry by entry as it would from server.yaml.
func normalized(p OutboundPolicy) OutboundPolicy {
	if hosts, err := serverconfig.NormalizeOutboundPrivateHosts(p.AllowPrivateHosts); err == nil {
		p.AllowPrivateHosts = hosts
	}
	if p.AllowPrivateHosts == nil {
		p.AllowPrivateHosts = []string{}
	}
	return p
}
