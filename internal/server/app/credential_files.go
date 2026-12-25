package app

import (
	"fmt"
	"log/slog"
	"os"

	"gpuworks.ai/gpuworks/internal/securefile"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/server/installcred"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// openCredentialStore enforces credential permissions and creation policy
// before the rest of the server allocates resources or accepts requests.
func openCredentialStore(cfg Config, events *bus.Bus, log *slog.Logger) (*store.Store, string, error) {
	return openCredentialStoreWith(cfg, log, func(o store.OpenOptions) (*store.Store, error) {
		return store.OpenWith(cfg.DBPath, events, o)
	})
}

// openCredentialStoreWith is openCredentialStore around the caller's way of
// opening the database: the same policy, key and account steps guard every
// kind of store this server runs on.
func openCredentialStoreWith(cfg Config, log *slog.Logger, open func(store.OpenOptions) (*store.Store, error)) (*store.Store, string, error) {
	policy, master, err := startupCredentials(cfg, log)
	if err != nil {
		return nil, "", err
	}
	st, err := open(storeOptions(cfg, policy))
	if err != nil {
		return nil, "", err
	}
	if err := admitCredentialStore(cfg, st, log, policy); err != nil {
		_ = st.Close()
		return nil, "", err
	}
	return st, master, nil
}

// startupCredentials is the part of openCredentialStore that needs no
// database: extension validation, credential file protection and the
// credential encryption key.
func startupCredentials(cfg Config, log *slog.Logger) (securefile.Policy, string, error) {
	policy, err := protectedCredentialPolicy(cfg, log)
	if err != nil {
		return securefile.Policy{}, "", err
	}
	master, err := masterSecret(cfg, policy)
	if err != nil {
		return securefile.Policy{}, "", fmt.Errorf("load credential encryption key: %w", err)
	}
	return policy, master, nil
}

// protectedCredentialPolicy validates the extensions and protects the
// credential files, without reading or creating the credential encryption
// key.
func protectedCredentialPolicy(cfg Config, log *slog.Logger) (securefile.Policy, error) {
	if err := cfg.Extensions.validate(); err != nil {
		return securefile.Policy{}, err
	}
	policy, err := startupCredentialPolicy(cfg)
	if err != nil {
		return securefile.Policy{}, err
	}
	if err := protectStartupCredentials(cfg, log, policy); err != nil {
		return securefile.Policy{}, err
	}
	return policy, nil
}

// storeOptions are the options every store of this server opens with.
func storeOptions(cfg Config, policy securefile.Policy) store.OpenOptions {
	return store.OpenOptions{Policies: []securefile.Policy{policy}, Extensions: MigrationSets(cfg.Extensions), Audit: AuditEnabled(cfg.Extensions)}
}

// admitCredentialStore is the part of openCredentialStore that follows the
// open: it refuses stored plugin state this build cannot run and creates the
// first administrator. It writes, so a store whose business is closed is
// admitted only once it opens.
func admitCredentialStore(cfg Config, st *store.Store, log *slog.Logger, policy securefile.Policy) error {
	if err := checkStoredPluginState(cfg, st); err != nil {
		return err
	}
	return bootstrapAdminAccount(cfg, st, log, policy)
}

func startupCredentialPolicy(cfg Config) (securefile.Policy, error) {
	if cfg.ConfigPath == "" {
		return securefile.Policy{}, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return securefile.Policy{}, fmt.Errorf("identify installation for credential protection: %w", err)
	}
	layout, reason := selfinstall.LayoutOfRunning(cfg.ConfigPath, cfg.DataDir, executable)
	if reason != "" {
		return securefile.Policy{}, nil
	}
	return selfinstall.SensitiveFilePolicy(layout)
}

func protectStartupCredentials(cfg Config, log *slog.Logger, policies ...securefile.Policy) error {
	if err := installcred.ProtectInitialCredentials(cfg.DataDir, policies...); err != nil {
		return fmt.Errorf("protect initial credentials: %w", err)
	}
	if cfg.ConfigPath == "" {
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("identify installation for credential protection: %w", err)
	}
	layout, reason := selfinstall.LayoutOfRunning(cfg.ConfigPath, cfg.DataDir, executable)
	if reason != "" {
		return nil
	}
	warn := func(path string, err error) {
		if log != nil {
			log.Warn("cannot protect backup snapshot; have its owner or root restrict it", "path", path, "err", err)
		}
	}
	if err := selfinstall.HardenSensitiveFiles(layout, warn); err != nil {
		return fmt.Errorf("protect installation credentials: %w", err)
	}
	return nil
}

// forgetInitialCredentials removes the install-time admin record once the
// console has replaced the password it holds.
func forgetInitialCredentials(cfg Config) func(username string) error {
	return func(username string) error {
		policy, err := startupCredentialPolicy(cfg)
		if err != nil {
			return err
		}
		return installcred.ForgetInitialCredentials(cfg.DataDir, username, policy)
	}
}

// checkStoredPluginState refuses to start a server older than the plugin
// state a newer server persisted (PLUGIN_STATE_TOO_NEW, naming the version
// to run instead): a downgrade is detected, never migrated (ADR 0071,
// decision 16). It refuses a database that keeps audit events the same way
// when this build records none.
func checkStoredPluginState(cfg Config, st *store.Store) error {
	markers, err := st.PluginMarkers()
	if err != nil {
		return fmt.Errorf("read plugin state markers: %w", err)
	}
	return compat.CheckStartup(markers, AuditEnabled(cfg.Extensions))
}
