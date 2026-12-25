package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/clustersettings"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/storagerules"
	"gpuworks.ai/gpuworks/internal/version"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// serverSettings serves api.ServerSettings from the running configuration and
// server.yaml. Saved listen changes take effect on the next start.
type serverSettings struct {
	cfg              Config
	host             serverconfig.Host
	readPrivateHosts func() []string
	// restart ends the process for the service manager to start again; nil
	// when nothing would start it (development, the nohup service mode).
	restart func()
	// snapshot writes a consistent copy of the live database, for the backup
	// a console upgrade takes; nil when there is no database.
	snapshot func(dest string) error
	// replicated: the database is a single member's replicated database,
	// which the new release copies into the snapshot at its first start
	// (docs/adr/0108).
	replicated bool
	// clusterMember: this server is a member of a control plane cluster
	// (haRuntime.clusterMember). Its listen addresses and its restart are
	// its own, which the console cannot reach through the cluster: they are
	// refused with SERVER_SETTING_PER_MEMBER (ADR 0120 decision 6.4).
	clusterMember bool
	// cluster holds the update channel, the automatic update checks, the
	// usage report and the outbound policy of a cluster member in the
	// replicated database instead of server.yaml (ADR 0120 decision 6);
	// nil on a single server, which keeps them in server.yaml.
	cluster *clustersettings.Settings
	// store records changes and saves those of a cluster member; nil when
	// there is no database.
	store *store.Store
	// markers reads the live database's version markers, which decide the
	// releases a console upgrade may switch to (datafloor.CheckRelease); nil
	// when there is no database.
	markers func() ([]extapi.Marker, error)
	// dataFileTenancy raises the tenancy records of this member's ux.db and
	// stats.db (readyDataFiles); nil when serve opened none.
	dataFileTenancy func(version int) error
	// executablePath replaces os.Executable in tests.
	executablePath string
	// inSharedRoot is selfinstall.Layout.InSharedRoot; tests, which cannot
	// install under /opt/gpuworks, name their own tree the shared root.
	inSharedRoot func(selfinstall.Layout) bool

	mu    sync.Mutex
	saved serverconfig.Listen
	// channel is update_channel as last read or saved; empty follows the build.
	channel string
	// manualChecks is auto_check_updates: false as last read or saved.
	manualChecks bool
	// usageReportOff is usage_report: false as last read or saved.
	usageReportOff bool
	// authLocalPassword, authExternalProvision, sessionIdleTimeout and
	// sessionMaxLifetime hold the single-server values from server.yaml (or
	// saved through the settings API); cluster members read s.cluster instead.
	authLocalPassword     string
	authExternalProvision string
	sessionIdleTimeout    time.Duration
	sessionMaxLifetime    time.Duration
	// installID is set once at assembly (see installIDOf) and never changes.
	installID string
	// entryProof answers GET /api/v1/entry-proof; accessAddress manages
	// checking, saving, clearing, and convergence status (ADR 0153).
	entryProof    *accessaddress.ProofResponder
	accessAddress *accessaddress.Service
	converger     *accessaddress.Converger
	slurm         *slurmcluster.Memory
}

func newServerSettings(cfg Config, restart func(), snapshot func(dest string) error) *serverSettings {
	host := cfg.Host
	if host.RouteIP == nil && host.Interfaces == nil {
		host = serverconfig.SystemHost()
	}
	ap := (auth.PolicySetting{LocalPassword: cfg.AuthLocalPassword, ExternalProvision: cfg.AuthExternalProvision}).Normalized()
	sp := (auth.SessionPolicy{IdleTimeout: cfg.SessionIdleTimeout, MaxLifetime: cfg.SessionMaxLifetime}).Normalized()
	return &serverSettings{
		cfg: cfg, host: host, readPrivateHosts: privateHostPermissions(cfg, nil),
		restart: restart, snapshot: snapshot, inSharedRoot: selfinstall.Layout.InSharedRoot,
		saved: cfg.Listen, channel: cfg.UpdateChannel, manualChecks: cfg.ManualUpdateChecks, usageReportOff: cfg.UsageReportOff,
		authLocalPassword: ap.LocalPassword, authExternalProvision: ap.ExternalProvision,
		sessionIdleTimeout: sp.IdleTimeout, sessionMaxLifetime: sp.MaxLifetime,
	}
}

var (
	_ api.ServerSettings           = (*serverSettings)(nil)
	_ api.AuthSessionSettings      = (*serverSettings)(nil)
	_ api.AuthSessionPolicyManager = (*serverSettings)(nil)
)

// serverSettings returns the app's settings, building them for an App
// assembled without New (handler unit tests).
func (a *App) serverSettings() *serverSettings {
	if a.settings == nil {
		a.settings = newServerSettings(a.cfg, nil, nil)
	}
	return a.settings
}

// LoopbackURL is the base URL this server answers on over loopback, for the
// requests it makes to itself. Every listening port also takes 127.0.0.1
// (serverconfig.Bindings), so the first console port is enough.
func (s *serverSettings) LoopbackURL() string {
	for _, b := range s.cfg.bindings() {
		if !b.Serves(serverconfig.FunctionConsole) {
			continue
		}
		_, port, err := net.SplitHostPort(b.Addr)
		if err != nil || port == "" {
			continue
		}
		return "http://" + net.JoinHostPort("127.0.0.1", port)
	}
	return ""
}

func (s *serverSettings) Listen() dto.ServerListen {
	s.mu.Lock()
	saved := s.saved
	s.mu.Unlock()
	out := dto.ServerListen{
		Console: nonNil(saved.Console), Agent: nonNil(saved.Agent), Gateway: nonNil(saved.Gateway),
		ConfigPath: s.cfg.ConfigPath,
		Editable:   s.cfg.ConfigPath != "" && !s.cfg.ListenOverridden && !s.clusterMember,
		Overridden: s.cfg.ListenOverridden,
		PerMember:  s.clusterMember,
		Running:    []dto.ServerBinding{},
	}
	for _, b := range s.cfg.bindings() {
		out.Running = append(out.Running, dto.ServerBinding{Addr: b.Addr, Functions: b.Functions})
	}
	if out.Editable {
		out.RestartPending = !sameBindings(serverconfig.Bindings(saved), s.cfg.bindings())
	}
	out.RestartMode, out.RestartCommand = "command", s.restartCommand()
	if s.restart != nil && !s.clusterMember {
		out.RestartMode, out.RestartCommand = "self", ""
	}
	return out
}

// UpdateChannel is the channel update checks and upgrades read, and whether
// the console may change it (only with a server.yaml to keep it in, or on a
// cluster member, which keeps it in the replicated database).
func (s *serverSettings) UpdateChannel() (string, bool) {
	s.mu.Lock()
	channel := s.channel
	s.mu.Unlock()
	if s.cluster != nil {
		channel = s.cluster.Current().UpdateChannel
	}
	if channel == "" {
		channel = version.Channel
	}
	return channel, s.cluster != nil || s.cfg.ConfigPath != ""
}

// SetUpdateChannel saves update_channel in server.yaml and applies it at once:
// unlike the listen addresses, nothing has to restart to read it.
func (s *serverSettings) SetUpdateChannel(channel string) error {
	if s.cluster != nil {
		if !distribution.KnownChannel(channel) {
			return &api.ServerSettingsError{Code: api.ErrorUpdateChannelInvalid,
				Fallback: "unknown update channel " + channel, Params: map[string]any{"channel": channel}}
		}
		return s.cluster.SetUpdateChannel(channel)
	}
	if s.cfg.ConfigPath == "" {
		return &api.ServerSettingsError{Code: api.ErrorUpdateChannelReadOnly,
			Fallback: "the server was started without server.yaml, so its update channel cannot be changed here"}
	}
	if !distribution.KnownChannel(channel) {
		return &api.ServerSettingsError{Code: api.ErrorUpdateChannelInvalid,
			Fallback: "unknown update channel " + channel, Params: map[string]any{"channel": channel}}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := serverconfig.SetUpdateChannel(s.cfg.ConfigPath, channel); err != nil {
		return err
	}
	s.channel = channel
	return nil
}

// AutoCheckUpdates is whether the server checks the channel by itself, and
// whether the console may change it (only with a server.yaml to keep it in).
func (s *serverSettings) AutoCheckUpdates() (bool, bool) {
	if s.cluster != nil {
		return s.cluster.Current().AutoCheckUpdates, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.manualChecks, s.cfg.ConfigPath != ""
}

// SetAutoCheckUpdates saves auto_check_updates in server.yaml and applies it
// at once.
func (s *serverSettings) SetAutoCheckUpdates(on bool) error {
	if s.cluster != nil {
		return s.cluster.SetAutoCheckUpdates(on)
	}
	if s.cfg.ConfigPath == "" {
		return &api.ServerSettingsError{Code: api.ErrorUpdateAutoCheckReadOnly,
			Fallback: "the server was started without server.yaml, so automatic update checks cannot be changed here"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := serverconfig.SetAutoCheckUpdates(s.cfg.ConfigPath, on); err != nil {
		return err
	}
	s.manualChecks = !on
	return nil
}

// UsageReport is whether the installation takes part in the user experience
// improvement program, and whether the console may change it. Only an
// installation (a server started with server.yaml) takes part: a server a
// test or a developer starts without one never reports.
func (s *serverSettings) UsageReport() (bool, bool) {
	if s.cluster != nil {
		return s.cluster.Current().UsageReport, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	installed := s.cfg.ConfigPath != ""
	return installed && !s.usageReportOff, installed
}

// SetUsageReport saves usage_report in server.yaml and applies it at once.
func (s *serverSettings) SetUsageReport(on bool) error {
	if s.cluster != nil {
		return s.cluster.SetUsageReport(on)
	}
	if s.cfg.ConfigPath == "" {
		return &api.ServerSettingsError{Code: api.ErrorUsageReportReadOnly,
			Fallback: "the server was started without server.yaml, so the usage report cannot be changed here"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := serverconfig.SetUsageReport(s.cfg.ConfigPath, on); err != nil {
		return err
	}
	s.usageReportOff = !on
	return nil
}

// InstallID names this installation to the update channel.
func (s *serverSettings) InstallID() string { return s.installID }

// installIDOf derives the installation's name from its master secret with a
// keyed hash, so the channel can tell installations apart and the secret
// cannot be recovered from the name.
func installIDOf(master string) string {
	mac := hmac.New(sha256.New, []byte(master))
	mac.Write([]byte("gpuworks update channel installation id"))
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

func (s *serverSettings) restartCommand() string {
	if s.cfg.ConfigPath == "" {
		return "gpuworks restart"
	}
	return "gpuworks restart --dir " + selfinstall.DirOfConfig(s.cfg.ConfigPath)
}

func (s *serverSettings) UpdateListen(update dto.ServerListenUpdate, localAddr string) (dto.ServerListen, error) {
	if s.clusterMember {
		return dto.ServerListen{}, s.perMember("listen")
	}
	if s.cfg.ConfigPath == "" {
		return dto.ServerListen{}, &api.ServerSettingsError{Code: api.ErrorServerListenReadOnly,
			Fallback: "the server was started without server.yaml, so its addresses cannot be changed here"}
	}
	if s.cfg.ListenOverridden {
		return dto.ServerListen{}, &api.ServerSettingsError{Code: api.ErrorServerListenReadOnly,
			Fallback: "--addr on the command line overrides server.yaml; remove it to manage addresses here"}
	}
	next := serverconfig.Listen{Console: update.Console, Agent: update.Agent, Gateway: update.Gateway}
	if err := next.Validate(); err != nil {
		return dto.ServerListen{}, &api.ServerSettingsError{Code: api.ErrorServerListenInvalid, Fallback: err.Error(), Params: map[string]any{"reason": err.Error()}}
	}
	if s.cfg.TLSCertFile != "" || s.cfg.TLSKeyFile != "" {
		candidate := s.cfg
		candidate.Listen = next
		if _, err := candidate.listenerTLS(); err != nil {
			return dto.ServerListen{}, &api.ServerSettingsError{Code: api.ErrorServerListenInvalid, Fallback: err.Error(), Params: map[string]any{"reason": err.Error()}}
		}
	}
	if len(next.Of(serverconfig.FunctionConsole)) == 0 {
		return dto.ServerListen{}, &api.ServerSettingsError{Code: api.ErrorServerListenInvalid, Fallback: "the console needs an address", Params: map[string]any{"reason": "listen.console is empty"}}
	}
	local, err := serverconfig.LocalIPs(s.host)
	if err != nil {
		return dto.ServerListen{}, err
	}
	for _, fn := range serverconfig.Functions {
		for _, addr := range next.Of(fn) {
			ip, _, _ := serverconfig.SplitAddr(addr)
			if !ip.IsUnspecified() && !ip.IsLoopback() && !local[ip.String()] {
				return dto.ServerListen{}, notLocal(addr)
			}
		}
	}
	if !keepsConsole(next, localAddr) {
		return dto.ServerListen{}, &api.ServerSettingsError{Code: api.ErrorServerListenLockout,
			Fallback: fmt.Sprintf("you are connected through %s, which would no longer serve the console after a restart", localAddr),
			Params:   map[string]any{"address": localAddr}}
	}
	s.mu.Lock()
	err = serverconfig.SetListen(s.cfg.ConfigPath, next)
	if err == nil {
		s.saved = next
	}
	s.mu.Unlock()
	if err != nil {
		return dto.ServerListen{}, err
	}
	return s.Listen(), nil
}

func notLocal(addr string) error {
	return &api.ServerSettingsError{Code: api.ErrorServerListenNotLocal,
		Fallback: fmt.Sprintf("%s is not an address of this machine", addr),
		Params:   map[string]any{"address": addr}}
}

// keepsConsole reports whether the address a request arrived on still serves
// the console under a new configuration. Loopback always does.
func keepsConsole(next serverconfig.Listen, localAddr string) bool {
	ip, port, err := serverconfig.SplitAddr(localAddr)
	if err != nil || serverconfig.ServesEverything(ip) {
		return true
	}
	for _, b := range serverconfig.Bindings(next) {
		if !b.Serves(serverconfig.FunctionConsole) {
			continue
		}
		bip, bport, err := serverconfig.SplitAddr(b.Addr)
		if err != nil || bport != port {
			continue
		}
		if bip.IsUnspecified() || bip.Equal(ip) {
			return true
		}
	}
	return false
}

func (s *serverSettings) Restart() error {
	if s.clusterMember {
		return s.perMember("restart")
	}
	if s.restart == nil {
		return &api.ServerSettingsError{Code: api.ErrorServerRestartManual,
			Fallback: "no service manager restarts this server; run " + s.restartCommand() + " on its host",
			Params:   map[string]any{"command": s.restartCommand()}}
	}
	s.restart()
	return nil
}

// AuthLocalPassword is the sign-in local_password policy in effect.
func (s *serverSettings) AuthLocalPassword() string {
	if s.cluster != nil {
		return s.cluster.Current().Auth.LocalPassword
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authLocalPassword
}

// AuthExternalProvision is the external identity provisioning policy in effect.
func (s *serverSettings) AuthExternalProvision() string {
	if s.cluster != nil {
		return s.cluster.Current().Auth.ExternalProvision
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authExternalProvision
}

// SessionDurations are the management session idle and absolute timeouts in effect.
func (s *serverSettings) SessionDurations() (time.Duration, time.Duration) {
	if s.cluster != nil {
		p := s.cluster.Current().Session
		return p.IdleTimeout, p.MaxLifetime
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionIdleTimeout, s.sessionMaxLifetime
}

// SetAuthPolicy saves auth_policy to the replicated database on a cluster
// member, or to server.yaml on a single server, and applies it at once.
func (s *serverSettings) SetAuthPolicy(ctx context.Context, a store.Audit, localPassword, externalProvision string) error {
	p := (auth.PolicySetting{LocalPassword: localPassword, ExternalProvision: externalProvision}).Normalized()
	if err := p.Validate(); err != nil {
		return err
	}
	if s.cluster != nil {
		return s.cluster.SetAuthPolicy(ctx, clustersettings.AuthPolicy{
			LocalPassword:     p.LocalPassword,
			ExternalProvision: p.ExternalProvision,
		}, s.store.SettingRowWriter(a))
	}
	return s.saveToFile(ctx, a, store.SettingAuthPolicy, func() error {
		return serverconfig.SetAuth(s.cfg.ConfigPath, serverconfig.Auth{
			LocalPassword: p.LocalPassword,
			External:      serverconfig.AuthExternal{Provision: p.ExternalProvision},
		})
	}, func() {
		s.authLocalPassword = p.LocalPassword
		s.authExternalProvision = p.ExternalProvision
	})
}

// SetSessionPolicy saves session_policy to the replicated database on a
// cluster member, or to server.yaml on a single server, and applies it at once.
func (s *serverSettings) SetSessionPolicy(ctx context.Context, a store.Audit, idleTimeout, maxLifetime time.Duration) error {
	if idleTimeout <= 0 || maxLifetime <= 0 {
		return fmt.Errorf("session_idle_timeout and session_max_lifetime must be positive")
	}
	if s.cluster != nil {
		return s.cluster.SetSessionPolicy(ctx, clustersettings.SessionPolicy{
			IdleTimeout: idleTimeout,
			MaxLifetime: maxLifetime,
		}, s.store.SettingRowWriter(a))
	}
	return s.saveToFile(ctx, a, store.SettingSessionPolicy, func() error {
		return serverconfig.SetSessionPolicy(s.cfg.ConfigPath, idleTimeout, maxLifetime)
	}, func() {
		s.sessionIdleTimeout = idleTimeout
		s.sessionMaxLifetime = maxLifetime
	})
}

// saveToFile saves key in server.yaml by write, puts it in effect by apply and
// then records the change. The event follows the file, so it is lost when the
// process ends in between, and a slow audit storage delays only the answer.
func (s *serverSettings) saveToFile(ctx context.Context, a store.Audit, key store.SettingKey, write func() error, apply func()) error {
	if s.cfg.ConfigPath == "" {
		return &api.ServerSettingsError{
			Code:     api.ErrorServerSettingReadOnly,
			Fallback: "the server was started without server.yaml, so " + key.String() + " cannot be changed here",
			Params:   map[string]any{"setting": key.String()},
		}
	}
	s.mu.Lock()
	err := write()
	if err == nil {
		apply()
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if s.store != nil {
		_ = s.store.AppendAudit(ctx, a, store.SettingAuditObject(key), store.AuditResultOK, "") // logged and counted there
	}
	return nil
}

// clusterServerSettings are a cluster member's business settings of
// server.yaml, kept in the replicated database; nil on a single server.
// This member's server.yaml values seed the rows the cluster lacks and stand
// in for them until it has them.
func clusterServerSettings(cfg Config, settings *replicated.Group, st *store.Store, ha haRuntime, log *slog.Logger) *clustersettings.Settings {
	if ha == nil || !ha.clusterMember() {
		return nil
	}
	sess := (auth.SessionPolicy{IdleTimeout: cfg.SessionIdleTimeout, MaxLifetime: cfg.SessionMaxLifetime}).Normalized()
	return clustersettings.New(settings, st, clustersettings.Values{
		UpdateChannel: cfg.UpdateChannel, AutoCheckUpdates: !cfg.ManualUpdateChecks,
		// A server started without server.yaml never reports (UsageReport).
		UsageReport: cfg.ConfigPath != "" && !cfg.UsageReportOff,
		Outbound:    clustersettings.OutboundPolicy{RestrictPrivateHosts: cfg.OutboundRestrictPrivateHosts, AllowPrivateHosts: cfg.OutboundAllowPrivateHosts},
		Auth:        clustersettings.AuthPolicy{LocalPassword: cfg.AuthLocalPassword, ExternalProvision: cfg.AuthExternalProvision},
		Session:     clustersettings.SessionPolicy{IdleTimeout: sess.IdleTimeout, MaxLifetime: sess.MaxLifetime},
	}, log)
}

// perMember refuses a change to setting ("listen" or "restart") of one
// member of a control plane cluster. A console request reaches whichever
// member serves business, not the member the operator means, so the change
// is made on that member's host: listen in its server.yaml (configPath, the
// path on this member; members are normally installed alike), then the
// members restarted one at a time through their own service units, as the
// cluster documentation describes (ADR 0120 decision 6.4, product decision 5).
func (s *serverSettings) perMember(setting string) error {
	return &api.ServerSettingsError{Code: api.ErrorServerSettingPerMember,
		Fallback: "on a control plane cluster each member has its own " + setting +
			"; edit the member's server.yaml on its host and restart the members one at a time as the cluster documentation describes",
		Params: map[string]any{"setting": setting, "config_path": s.cfg.ConfigPath}}
}

func sameBindings(a, b []serverconfig.Binding) bool {
	key := func(bs []serverconfig.Binding) string {
		parts := make([]string, 0, len(bs))
		for _, x := range bs {
			fns := append([]string(nil), x.Functions...)
			sort.Strings(fns)
			parts = append(parts, x.Addr+"="+strings.Join(fns, ","))
		}
		sort.Strings(parts)
		return strings.Join(parts, ";")
	}
	return key(a) == key(b)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// StorageDeniedPaths is local policy, never editable through the management
// API. A configuration that never set the list keeps the built-in one.
func (s *serverSettings) StorageDeniedPaths() []string {
	if s.cfg.StorageDeniedPaths == nil {
		return storagerules.DefaultDeniedPaths()
	}
	return append([]string{}, s.cfg.StorageDeniedPaths...)
}
