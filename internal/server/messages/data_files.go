package messages

// ErrorDataFileAheadOfDatabase refuses a start whose standalone data file
// (ux.db, stats.db) was written under a higher tenancy version of the main
// database than the main database now holds: the main database was restored
// from an older snapshot, and the file may hold another tenant's records
// under ids the restored database gives out again (ADR 0094 decision 7.4).
// Params: file, version, database_version.
const ErrorDataFileAheadOfDatabase = "DATA_FILE_AHEAD_OF_DATABASE"

// ErrorServerReleaseTooOldForData refuses switching the server to a release
// older than the data needs: once a second tenant has existed (the
// "tenancy" marker at version 2), only a release that refuses core markers
// it does not read may run on the data, v26.12.0 or later (ADR 0094
// decision 7.4); and once the data keeps audit events (the "audit" marker,
// ADR 0104 decision 1). A client words the two by marker. Params: release, needs, marker, version.
const ErrorServerReleaseTooOldForData = "SERVER_RELEASE_TOO_OLD_FOR_DATA"
