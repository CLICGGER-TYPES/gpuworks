package messages

// Uninstall checklist: why the server.database item of `gpuworks uninstall`
// is unknown, so that `--json` readers need not parse its summary
// (docs/adr/0107). The item's details carry the error, and its params the
// values UninstallDatabaseCodes lists for its code.
const (
	// ErrorUninstallDatabaseInUse: a running server (or another gpuworks
	// process) holds the replicated database; stop it first, or retain
	// resources explicitly.
	ErrorUninstallDatabaseInUse = "UNINSTALL_DATABASE_IN_USE"
	// ErrorUninstallDatabaseNeedsClusterRuntime: the database is replicated and
	// this build has no cluster runtime to read it; run the installed
	// binary.
	ErrorUninstallDatabaseNeedsClusterRuntime = "UNINSTALL_DATABASE_NEEDS_CLUSTER_RUNTIME"
	// ErrorUninstallDatabaseNotRead: the database could not be read for
	// another reason, given in the details.
	ErrorUninstallDatabaseNotRead = "UNINSTALL_DATABASE_NOT_READ"
	// ErrorUninstallDatabaseChanging: the SQLite database changed during
	// every one of params.attempts attempts to copy it: a running server
	// keeps writing to it.
	ErrorUninstallDatabaseChanging = "UNINSTALL_DATABASE_CHANGING"
	// ErrorUninstallDatabaseRollbackJournal: a rollback journal lies beside
	// the SQLite database, so a copy of it would not be consistent.
	ErrorUninstallDatabaseRollbackJournal = "UNINSTALL_DATABASE_ROLLBACK_JOURNAL"
	// ErrorUninstallDatabaseTooLarge: the SQLite database file itself
	// (params.size_mib) is over the snapshot's size limit (params.limit_mib);
	// stopping the server does not change that.
	ErrorUninstallDatabaseTooLarge = "UNINSTALL_DATABASE_TOO_LARGE"
	// ErrorUninstallDatabaseWALTooLarge: the SQLite database's write-ahead
	// log (params.size_mib) is over the snapshot's size limit
	// (params.limit_mib); a stopped server has checkpointed it.
	ErrorUninstallDatabaseWALTooLarge = "UNINSTALL_DATABASE_WAL_TOO_LARGE"
	// ErrorUninstallDatabaseSnapshotTimeout: the snapshot was not finished
	// in the time it was allowed (params.seconds: the checklist's own
	// limit, or the caller's when that is shorter).
	ErrorUninstallDatabaseSnapshotTimeout = "UNINSTALL_DATABASE_SNAPSHOT_TIMEOUT"
	// ErrorUninstallDatabaseNotInspected: this uninstall was given no way
	// to read the database's resources.
	ErrorUninstallDatabaseNotInspected = "UNINSTALL_DATABASE_NOT_INSPECTED"
	// ErrorUninstallDatabaseNoObservations: reading the database's resources
	// answered nothing at all, which is not an empty inventory.
	ErrorUninstallDatabaseNoObservations = "UNINSTALL_DATABASE_NO_OBSERVATIONS"
)

// UninstallDatabaseCodes lists the uninstall checklist codes with the names
// of the params each one's item carries, for the check that clients carry
// text for each and interpolate nothing else.
func UninstallDatabaseCodes() map[string][]string {
	return map[string][]string{
		ErrorUninstallDatabaseInUse:               nil,
		ErrorUninstallDatabaseNeedsClusterRuntime: nil,
		ErrorUninstallDatabaseNotRead:             nil,
		ErrorUninstallDatabaseChanging:            {"attempts"},
		ErrorUninstallDatabaseRollbackJournal:     nil,
		ErrorUninstallDatabaseTooLarge:            {"size_mib", "limit_mib"},
		ErrorUninstallDatabaseWALTooLarge:         {"size_mib", "limit_mib"},
		ErrorUninstallDatabaseSnapshotTimeout:     {"seconds"},
		ErrorUninstallDatabaseNotInspected:        nil,
		ErrorUninstallDatabaseNoObservations:      nil,
	}
}
