package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/securefile"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/datafloor"
	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// servingBackend is the database this build serves (app.ServingBackend).
// Tests replace it.
var servingBackend = app.ServingBackend

// servingBackend is the backend every maintenance command opens the
// database with: the one serve opens it with (docs/adr/0107 decision 1).
func (o Options) servingBackend() store.RuntimeBackend { return servingBackend() }

// openMaintenanceStore opens the database for migrate, reset-password,
// the plugin commands, the support bundle and extra commands: the core
// migrations, then the build's extension migrations, exactly as the server
// runs them when it starts. lockHeld says the caller already holds the data
// directory's server.lock (openStoppedHost).
//
// Like serve, it refuses a database a newer build wrote: a core version
// marker this build does not read is PLUGIN_STATE_TOO_NEW (compat.CheckStartup,
// ADR 0094 decision 7.4), and the store is closed again. `gpuworks plugin
// compat` reads the markers without this open, so it still reports them.
func (o Options) openMaintenanceStore(dbPath string, policy securefile.Policy, lockHeld bool) (*store.Store, error) {
	opts := o.maintenanceOptions(policy)
	release, err := lockReplicatedDatabase(dbPath, opts.Backend, lockHeld)
	if err != nil {
		return nil, err
	}
	opts.Release = release
	st, err := store.OpenMaintenance(context.Background(), dbPath, bus.New(), opts)
	if err != nil {
		return nil, err
	}
	if err := o.checkMaintenanceMarkers(st); err != nil {
		return nil, errors.Join(err, st.Close())
	}
	return st, nil
}

// releaseGuard refuses an upgrade to release (built at builtAt) when the database in dataDir
// is too new for it (datafloor.CheckRelease, ADR 0094 decision 7.4). Only a
// release below datafloor.ReleaseFloor reads the markers, on the backend this
// build serves; a database that is not there has none. A marker that cannot
// be read refuses such a release: the switch is not known to be safe.
//
// A build that serves the replicated database refuses to open the SQLite
// file of an installation not yet converted (store.SQLiteConversionRequiredError),
// yet that file is the data the switch would run on: the upgrade converts
// it, or the release switched to reads it as it is (docs/adr/0093
// amendment R4). The guard then reads its markers from the file as SQLite,
// without writing.
func (o Options) releaseGuard(_ context.Context, dataDir, release, builtAt string) error {
	target := datafloor.Release{ID: release, BuiltAt: builtAt}
	if !datafloor.BelowReleaseFloor(target) {
		return nil
	}
	db := filepath.Join(dataDir, "gpuworks.db")
	markers, err := o.readPluginMarkers(&pluginPaths{db: db})
	var convert *store.SQLiteConversionRequiredError
	if errors.As(err, &convert) {
		markers, err = store.ReadPluginMarkers(db)
	}
	var none *store.NoDatabaseError
	switch {
	case errors.Is(err, os.ErrNotExist), errors.As(err, &none):
		return nil
	case err != nil:
		return fmt.Errorf("read the version markers of %s before switching to %s: %w", db, release, err)
	}
	return datafloor.CheckRelease(markers, target)
}

// checkMaintenanceMarkers refuses st when it holds a core marker this build
// may not run on, as serve's start does.
func (o Options) checkMaintenanceMarkers(st *store.Store) error {
	markers, err := st.PluginMarkers()
	if err != nil {
		return fmt.Errorf("read plugin state markers: %w", err)
	}
	return compat.CheckStartup(markers, app.AuditEnabled(o.Extensions))
}

func (o Options) maintenanceOptions(policy securefile.Policy) store.OpenOptions {
	return store.OpenOptions{
		Policies:   []securefile.Policy{policy},
		Extensions: app.MigrationSets(o.Extensions),
		Backend:    o.servingBackend(),
		Audit:      app.AuditEnabled(o.Extensions),
	}
}

// lockReplicatedDatabase takes what a maintenance command needs before it
// opens a replicated database (docs/adr/0107 decisions 2, 3 and 5), in this
// order: the refusals the files decide, which create nothing; the data
// directory's server.lock, so that no server runs meanwhile and a starting
// one waits; and the refusal of a cluster member's directory. The returned
// function releases the lock; the store runs it once closed. SQLite needs
// none of this: it returns nil.
func lockReplicatedDatabase(dbPath string, backend store.RuntimeBackend, lockHeld bool) (func(), error) {
	if !backend.Replicated() {
		return nil, nil
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	if err := store.CheckMaintenanceDatabase(dbPath, backend); err != nil {
		return nil, err
	}
	dataDir := filepath.Dir(dbPath)
	release := func() {}
	if !lockHeld {
		var err error
		if release, err = requireServerStopped(dataDir); err != nil {
			return nil, err
		}
	}
	member, err := selfinstall.ClusterMember(dataDir)
	if err == nil && member {
		err = &store.ClusterMemberDatabaseError{Path: dbPath, Reason: "the cluster's enrollment configuration"}
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// replicatedReadRefused reports that a replicated database refused a
// maintenance open for what it is or who holds it: a running server, another
// process, no database, another owner, a cluster member, or a SQLite file
// still to convert. The install-time host setup step reports these instead
// of failing; any other error (server.yaml, the package host) still fails.
func replicatedReadRefused(err error) bool {
	var running *serverRunningError
	var inUse *store.DatabaseInUseError
	var none *store.NoDatabaseError
	var owner *store.DatabaseOwnerError
	var member *store.ClusterMemberDatabaseError
	var convert *store.SQLiteConversionRequiredError
	return errors.As(err, &running) || errors.As(err, &inUse) || errors.As(err, &none) || errors.As(err, &owner) || errors.As(err, &member) || errors.As(err, &convert)
}

// logNamespaceVersions reports, after migrate, the schema version of each of
// the build's extension migration sets beside the core version.
func logNamespaceVersions(log *slog.Logger, st *store.Store, ext app.Extensions) error {
	for _, set := range app.MigrationSets(ext) {
		v, err := st.NamespaceVersion(set.Namespace)
		if err != nil {
			return err
		}
		log.Info("extension schema migrated", "namespace", set.Namespace, "version", v)
	}
	return nil
}

// runMigratePostSteps runs the idempotent data steps that accompany an offline
// `gpuworks migrate`: normalizing stored deployment launch configurations and
// syncing the build's embedded catalogs when the build changed (ADR 0151).
func runMigratePostSteps(st *store.Store, log *slog.Logger) error {
	if err := app.NormalizeLaunchConfigs(st); err != nil {
		return err
	}
	applyEmbedded, build, err := app.EmbeddedCatalogsDue(st, log)
	if err != nil {
		return err
	}
	if applyEmbedded {
		if err := app.SyncInferenceCatalog(st); err != nil {
			return err
		}
		if err := app.SyncImageCatalog(st, log); err != nil {
			return err
		}
		if err := st.RecordEmbeddedCatalogsApplied(build); err != nil {
			return err
		}
	}
	return nil
}
