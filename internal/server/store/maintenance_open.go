package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// effectiveUID is the account the owner checks of a replicated database
// compare with. Tests replace it.
var effectiveUID = os.Geteuid

// OpenMaintenance opens the database of a maintenance command (migrate,
// reset-password, the plugin commands, extra commands) on o.Backend, the
// backend the build serves (docs/adr/0107):
//
//   - SQLite: OpenWith.
//   - Replicated: an existing single-member database only, never a new one.
//     It refuses before taking the runtime lease what it can tell from the
//     files (CheckMaintenanceDatabase), takes the lease without creating the
//     data directory, checks again under it and refuses a cluster member's
//     database. Root runs the database process as the database's owner.
//     The core and extension migrations run as serve runs them; serve's
//     startup writes do not.
//
// o.Release, when set, runs once the Store has closed, or when the open
// fails; the command line hangs server.lock on it.
func OpenMaintenance(ctx context.Context, path string, b *bus.Bus, o OpenOptions) (st *Store, err error) {
	defer func() {
		if err != nil && o.Release != nil {
			o.Release()
		}
	}()
	if err := o.ValidateRuntime(); err != nil {
		return nil, err
	}
	st, err = o.Backend.runtimeDatabase().openMaintenance(ctx, path, b, o)
	if err != nil {
		return nil, err
	}
	releaseOnClose(st, o.Release)
	return st, nil
}

// releaseOnClose runs release after st has closed its connections and its
// backend.
func releaseOnClose(st *Store, release func()) {
	if release == nil {
		return
	}
	closeBackend := st.closeBackend
	st.closeBackend = func() error {
		var err error
		if closeBackend != nil {
			err = closeBackend()
		}
		release()
		return err
	}
}

// CheckMaintenanceDatabase is the part of a maintenance open that needs no
// lock: on a replicated backend, the refusals the files alone decide. It
// creates nothing, so a command runs it before it takes any lock in the data
// directory. SQLite has nothing to check here.
func CheckMaintenanceDatabase(path string, backend RuntimeBackend) error {
	if !backend.Replicated() {
		return nil
	}
	_, err := inspectMaintenanceReplica(path)
	return err
}

// inspectMaintenanceReplica decides, from the files alone, whether a
// maintenance command may open the replicated database at path, and as whom
// its database process runs: nil is this process's account. It creates
// nothing and follows no symbolic link.
func inspectMaintenanceReplica(path string) (*cluster.HelperAccount, error) {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil, errors.New("a replicated database is opened by its filesystem path, not a SQLite URI or in-memory DSN")
	}
	dataDir := filepath.Dir(path)
	dir, err := os.Lstat(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &NoDatabaseError{Path: path}
	}
	if err != nil {
		return nil, err
	}
	if dir.Mode()&os.ModeSymlink != 0 {
		if dir, err = os.Stat(dataDir); err != nil {
			return nil, err
		}
	}
	if !dir.IsDir() {
		return nil, fmt.Errorf("data directory %s is not a directory", dataDir)
	}
	if _, err := os.Lstat(path); err == nil {
		return nil, sqliteConversionRequired(path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := os.Lstat(path + ".join"); err == nil {
		return nil, &ClusterMemberDatabaseError{Path: path, Reason: "an unfinished cluster join"}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	native, err := os.Lstat(path + ".dqlite")
	if errors.Is(err, os.ErrNotExist) {
		return nil, &NoDatabaseError{Path: path}
	}
	if err != nil {
		return nil, err
	}
	return maintenanceAccount(dir, native, path+".dqlite", effectiveUID())
}

// readMaintenanceWith opens the replicated database at path for a
// maintenance read and hands read its connection; o.Release runs once the
// database has closed, or when the open fails.
func readMaintenanceWith(ctx context.Context, path string, o OpenOptions, read func(context.Context, *gorm.DB) error) error {
	if o.Release != nil {
		defer o.Release()
	}
	return o.Backend.runtimeDatabase().readMaintenance(ctx, path, o, read)
}
