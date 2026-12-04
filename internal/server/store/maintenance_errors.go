package store

import (
	"fmt"
	"os"
	"path/filepath"
)

// The refusals of a maintenance open (OpenMaintenance, ReadPluginMarkersWith,
// ReadUninstallInventoryWith) and of a SQLite open beside a replicated
// database. They reach only command-line output and logs, so they carry no
// product code (docs/adr/0107); callers tell them apart with errors.As.

// NoDatabaseError is a maintenance open of a replicated database that finds
// none: a maintenance command never creates one, the first serve does.
type NoDatabaseError struct{ Path string }

func (e *NoDatabaseError) Error() string {
	return fmt.Sprintf("no database at %s (neither %s.dqlite nor a SQLite file); pass --data with the server's data directory, or start the server once to create it", e.Path, e.Path)
}

// DatabaseOwnerError is a replicated database whose directory belongs to
// another account than the one running the command, or whose data
// directory and native directory belong to different accounts. Owner is the
// native directory's uid, DataOwner the data directory's.
type DatabaseOwnerError struct {
	Dir              string
	Owner, DataOwner uint32
	User             int
}

func (e *DatabaseOwnerError) Error() string {
	if e.Owner != e.DataOwner {
		return fmt.Sprintf("the replicated database %s belongs to uid %d but its data directory to uid %d; restore the owner of the database directory before maintenance", e.Dir, e.Owner, e.DataOwner)
	}
	return fmt.Sprintf("the replicated database %s belongs to uid %d; run this command with sudo or as that account (running as uid %d)", e.Dir, e.Owner, e.User)
}

// DatabaseInUseError is a replicated database whose runtime lease another
// process holds: a server that does not honor server.lock, or another
// maintenance command.
type DatabaseInUseError struct {
	Path string
	Err  error
}

func (e *DatabaseInUseError) Error() string {
	return fmt.Sprintf("another gpuworks process holds the database %s; stop the server or wait for the command to finish", e.Path)
}

func (e *DatabaseInUseError) Unwrap() error { return e.Err }

// ClusterMemberDatabaseError is a database of a control-plane cluster member
// (joining, enrolled, with transport identity or with a second member):
// cluster commands maintain it, not the commands of a single server.
type ClusterMemberDatabaseError struct{ Path, Reason string }

func (e *ClusterMemberDatabaseError) Error() string {
	return fmt.Sprintf("%s is a control-plane cluster member's database (%s); maintain it with the cluster commands", e.Path, e.Reason)
}

// ReplicatedDatabaseError is a SQLite open of a path whose replicated
// database exists: it would create an empty SQLite file beside it, which the
// next start refuses. A build without the cluster runtime gets it for every
// replicated database.
type ReplicatedDatabaseError struct{ Path string }

func (e *ReplicatedDatabaseError) Error() string {
	return fmt.Sprintf("replicated database exists at %s.dqlite; use the installed gpuworks of a build with the cluster runtime instead of opening it as SQLite", e.Path)
}

// SQLiteConversionRequiredError is the replicated runtime refusing a SQLite
// main database where nothing converts it: a start after an upgrade the
// installed binary or the console drove, a binary replaced by hand, a
// maintenance command (docs/adr/0093 amendment R4). The install of the
// release's own archive converts it before the service starts, and so does
// an upgrade run with that archive's binary; the source is left as it was.
// InstallDir is where this executable is installed. A build maps it to its
// own code (cli.Options.ErrorCodes); the core gives it none.
type SQLiteConversionRequiredError struct{ Database, InstallDir string }

func (e *SQLiteConversionRequiredError) Error() string {
	return fmt.Sprintf("existing SQLite database %q must be converted before this server can start: unpack this release's archive and run the `gpuworks install --dir %s` of the binary in it, which converts the database before the service starts (`gpuworks upgrade --archive <archive> --dir %s`, run with that binary, does the same); the database was left unchanged", e.Database, e.InstallDir, e.InstallDir)
}

func sqliteConversionRequired(path string) error {
	dir := "<install directory>"
	if exe, err := os.Executable(); err == nil {
		dir = filepath.Dir(exe)
	}
	return &SQLiteConversionRequiredError{Database: path, InstallDir: dir}
}

// refuseBesideReplica refuses to let SQLite create the file of dsn beside an
// existing replicated database. An existing SQLite file is opened as before:
// converting it is how a replicated database replaces it.
func refuseBesideReplica(dsn string) error {
	path, err := DatabaseFilePath(dsn)
	if err != nil {
		return err
	}
	if path == "" {
		return nil
	}
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	if _, err := os.Lstat(path + ".dqlite"); err == nil {
		return &ReplicatedDatabaseError{Path: path}
	}
	return nil
}
