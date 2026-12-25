//go:build linux && dqlite

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// RuntimeConversionOutcome is what ConvertRuntimeSQLite did.
type RuntimeConversionOutcome string

const (
	// RuntimeConversionConverted: the SQLite main database was converted and
	// archived.
	RuntimeConversionConverted RuntimeConversionOutcome = "converted"
	// RuntimeConversionNative: the data directory already holds only the
	// replicated database.
	RuntimeConversionNative RuntimeConversionOutcome = "native"
	// RuntimeConversionEmpty: there is no main database yet.
	RuntimeConversionEmpty RuntimeConversionOutcome = "empty"
)

// RuntimeConversion is the result of ConvertRuntimeSQLite. OperationDir is
// the import's directory (consistent backup, archived source, recovery
// notes) when it converted.
type RuntimeConversion struct {
	Outcome      RuntimeConversionOutcome
	OperationDir string
}

// RuntimeConversionReason names a precondition a conversion would fail on.
type RuntimeConversionReason string

const (
	ConversionMasterKeyMissing RuntimeConversionReason = "master_key_missing"
	ConversionSchemaNewer      RuntimeConversionReason = "schema_newer"
	ConversionDiskSpace        RuntimeConversionReason = "disk_space"
	ConversionOwner            RuntimeConversionReason = "owner"
)

// RuntimeConversionPreconditionError is a conversion refused before anything
// changed. Only the fields of its Reason are set: Path for the master key,
// Version and Current for the schema, Need and Free (bytes) for the space,
// Owner and Account (uids) for the owner.
type RuntimeConversionPreconditionError struct {
	Reason           RuntimeConversionReason
	Path             string
	Version, Current int
	Need, Free       uint64
	Owner, Account   uint32
}

func (e *RuntimeConversionPreconditionError) Error() string {
	switch e.Reason {
	case ConversionMasterKeyMissing:
		return fmt.Sprintf("%s is missing or empty: the conversion keeps the original master key and never makes a new one (a key given only in GPUWORKS_MASTER_SECRET does not reach it: put it in this file)", e.Path)
	case ConversionSchemaNewer:
		return fmt.Sprintf("the SQLite database is at schema %d, newer than this build's %d: install a release at least as new as the one that wrote it", e.Version, e.Current)
	case ConversionDiskSpace:
		return fmt.Sprintf("the conversion needs %d bytes free beside the database, %d are free", e.Need, e.Free)
	case ConversionOwner:
		return fmt.Sprintf("the data directory belongs to uid %d, but the service runs as uid %d", e.Owner, e.Account)
	}
	return "SQLite conversion refused: " + string(e.Reason)
}

// RuntimeConversionInterruptedError is a data directory with an unfinished
// conversion or restore; Marker is the file that says so. Nothing changes
// until an operator has followed its recovery notes.
type RuntimeConversionInterruptedError struct{ Marker string }

func (e *RuntimeConversionInterruptedError) Error() string {
	return fmt.Sprintf("an earlier conversion or restore did not finish (%s): follow the recovery.txt of its operation directory before converting", e.Marker)
}

// RuntimeConversionConflictError is a data directory holding both a SQLite
// main database and a replicated one; nothing decides which is current.
type RuntimeConversionConflictError struct{ Database, Native string }

func (e *RuntimeConversionConflictError) Error() string {
	return fmt.Sprintf("both %s and %s exist: keep the one this installation serves and move the other away before installing", e.Database, e.Native)
}

// RuntimeConversionError is a conversion that failed after it started.
// OperationDir, when set, holds the recovery notes.
// Migrated says the source was migrated in place to the current schema
// before the import failed, so it is no longer the file it was: going back
// means restoring the database too, not only the binary.
type RuntimeConversionError struct {
	Database, OperationDir string
	Migrated               bool
	Err                    error
}

func (e *RuntimeConversionError) Error() string {
	msg := fmt.Sprintf("convert %s: %v", e.Database, e.Err)
	if e.OperationDir != "" {
		msg += fmt.Sprintf(" (operation directory %s)", e.OperationDir)
	}
	if e.Migrated {
		msg += "; the database was migrated to this release's schema first, so restore it from the snapshot with the binary"
	}
	return msg
}

func (e *RuntimeConversionError) Unwrap() error { return e.Err }

// conversionSpaceFactor is how many times the SQLite database (with its WAL)
// must be free: one consistent backup, and up to two in the native directory
// while the imported rows sit in the Raft log and dqlite's snapshot of them
// at once. The source is archived by rename (docs/adr/0093).
const conversionSpaceFactor = 3

// conversionFreeBytes reports the space available to unprivileged writers on
// dir's filesystem; tests replace it.
var conversionFreeBytes = func(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// conversionEuid is the user the conversion runs as; tests replace it.
var conversionEuid = func() uint32 { return uint32(os.Geteuid()) }

// InspectRuntimeSQLite reports, without changing anything, whether dataDir
// holds a SQLite main database to convert, and refuses what would make the
// conversion fail: an unfinished conversion or restore, both databases, no
// master key, audit events, a schema newer than this build, too little space.
func InspectRuntimeSQLite(dataDir string) (bool, error) {
	dbPath := filepath.Join(dataDir, "gpuworks.db")
	for _, marker := range []string{dbPath + ".maintenance", filepath.Join(dataDir, ".restore-in-progress")} {
		if _, err := os.Lstat(marker); err == nil {
			return false, &RuntimeConversionInterruptedError{Marker: marker}
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	db, err := existsPath(dbPath)
	if err != nil {
		return false, err
	}
	native, err := existsPath(dbPath + ".dqlite")
	if err != nil {
		return false, err
	}
	switch {
	case db && native:
		return false, &RuntimeConversionConflictError{Database: dbPath, Native: dbPath + ".dqlite"}
	case !db:
		return false, nil
	}
	keyPath := filepath.Join(dataDir, "master.key")
	if info, err := os.Stat(keyPath); err != nil || info.Size() == 0 {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return false, &RuntimeConversionPreconditionError{Reason: ConversionMasterKeyMissing, Path: keyPath}
	}
	if err := checkSQLiteAuditMarker(dbPath, false); err != nil {
		return false, err
	}
	version, err := sqliteSchemaVersion(dbPath)
	if err != nil {
		return false, err
	}
	if latest := LatestMigration(false); version > latest {
		return false, &RuntimeConversionPreconditionError{Reason: ConversionSchemaNewer, Version: version, Current: latest}
	}
	var size uint64
	for _, suffix := range []string{"", "-wal"} {
		if info, err := os.Stat(dbPath + suffix); err == nil {
			size += uint64(info.Size())
		}
	}
	free, err := conversionFreeBytes(dataDir)
	if err != nil {
		return false, err
	}
	if need := conversionSpaceFactor * size; free < need {
		return false, &RuntimeConversionPreconditionError{Reason: ConversionDiskSpace, Need: need, Free: free}
	}
	return true, nil
}

// ConvertRuntimeSQLite converts the SQLite main database of a stopped
// installation in dataDir to the single-member replicated database, in place:
// it migrates the source to the current schema when it is older, then hands
// it to ImportRuntimeSQLite. It must run as the user the service runs as. A
// directory with nothing to convert is left alone, so running it again is a
// no-op.
func ConvertRuntimeSQLite(ctx context.Context, dataDir string) (RuntimeConversion, error) {
	dbPath := filepath.Join(dataDir, "gpuworks.db")
	pending, err := InspectRuntimeSQLite(dataDir)
	if err != nil {
		return RuntimeConversion{}, err
	}
	if !pending {
		if native, err := existsPath(dbPath + ".dqlite"); err != nil {
			return RuntimeConversion{}, err
		} else if native {
			return RuntimeConversion{Outcome: RuntimeConversionNative}, nil
		}
		return RuntimeConversion{Outcome: RuntimeConversionEmpty}, nil
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return RuntimeConversion{}, err
	}
	if owner, ok := info.Sys().(*syscall.Stat_t); ok && owner.Uid != conversionEuid() {
		return RuntimeConversion{}, &RuntimeConversionPreconditionError{Reason: ConversionOwner, Owner: owner.Uid, Account: conversionEuid()}
	}
	missing, err := sqliteMissingMigrations(dbPath)
	if err != nil {
		return RuntimeConversion{}, &RuntimeConversionError{Database: dbPath, Err: err}
	}
	if missing > 0 {
		st, err := OpenRuntimeForMigration(ctx, dbPath, bus.New(), RuntimeBackend{})
		if err != nil {
			return RuntimeConversion{}, &RuntimeConversionError{Database: dbPath, Err: fmt.Errorf("migrate the SQLite database to the current schema: %w", err)}
		}
		if err := st.Close(); err != nil {
			return RuntimeConversion{}, &RuntimeConversionError{Database: dbPath, Err: err}
		}
	}
	operation, err := ImportRuntimeSQLite(ctx, dataDir, dbPath)
	if err != nil {
		return RuntimeConversion{}, &RuntimeConversionError{Database: dbPath, OperationDir: operation, Migrated: missing > 0, Err: err}
	}
	return RuntimeConversion{Outcome: RuntimeConversionConverted, OperationDir: operation}, nil
}

// checkSQLiteAuditMarker refuses to convert a SQLite database that keeps
// audit events the replicated one would not keep.
func checkSQLiteAuditMarker(path string, audit bool) error {
	db, err := openSQLiteImportReader(context.Background(), path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	return checkSourceAuditMarker(context.Background(), db, audit)
}

// sqliteSchemaVersion is the highest core migration a SQLite database
// records, read without writing to it; 0 when it records none.
func sqliteSchemaVersion(path string) (int, error) {
	db, err := openSQLiteImportReader(context.Background(), path, false)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var tables int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'").Scan(&tables); err != nil {
		return 0, fmt.Errorf("read the SQLite schema version: %w", err)
	}
	if tables == 0 {
		return 0, nil
	}
	var version sql.NullInt64
	if err := db.QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil {
		return 0, fmt.Errorf("read the SQLite schema version: %w", err)
	}
	return int(version.Int64), nil
}

// sqliteMissingMigrations counts the core migrations this build knows that a
// SQLite database does not record; the import accepts only a database that
// records every one.
func sqliteMissingMigrations(path string) (int, error) {
	db, err := openSQLiteImportReader(context.Background(), path, false)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	recorded := map[int]bool{}
	var tables int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'").Scan(&tables); err != nil {
		return 0, fmt.Errorf("read the SQLite migrations: %w", err)
	}
	if tables > 0 {
		rows, err := db.Query("SELECT version FROM schema_migrations")
		if err != nil {
			return 0, fmt.Errorf("read the SQLite migrations: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var version int
			if err := rows.Scan(&version); err != nil {
				return 0, err
			}
			recorded[version] = true
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}
	missing := 0
	for _, m := range coreMigrations(false) {
		if !recorded[m.Version] {
			missing++
		}
	}
	return missing, nil
}

func existsPath(path string) (bool, error) {
	if _, err := os.Lstat(path); err == nil {
		return true, nil
	} else if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else {
		return false, err
	}
}
