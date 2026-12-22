package messages

// Codes of a storage definition that cannot be saved or probed, shared by
// every use case that takes one.
const (
	// ErrorStorageNameInvalid: {name} is not 1-63 lowercase letters, digits
	// or hyphens.
	ErrorStorageNameInvalid = "STORAGE_NAME_INVALID"
	// ErrorStorageNameTaken: another storage has the name.
	ErrorStorageNameTaken = "STORAGE_NAME_TAKEN"
	// ErrorStorageExportInvalid: {export} is not host:/path, or an edit
	// would change a storage's export.
	ErrorStorageExportInvalid = "STORAGE_EXPORT_INVALID"
	// ErrorStorageExportTaken: another storage mounts the same export.
	ErrorStorageExportTaken = "STORAGE_EXPORT_ALREADY_REGISTERED"
	// ErrorStorageOptionsInvalid: the mount options are not allowed or too
	// long, as {detail} says.
	ErrorStorageOptionsInvalid = "STORAGE_OPTIONS_INVALID"
	// ErrorStoragePathInvalid: {path} has a form no storage can use.
	ErrorStoragePathInvalid = "STORAGE_PATH_INVALID"
	// ErrorStoragePathDenied: {path} is at or below a directory the server's
	// settings deny to storages.
	ErrorStoragePathDenied = "STORAGE_PATH_DENIED"
	// ErrorStoragePathRequired: the storage needs a directory and none is
	// given.
	ErrorStoragePathRequired = "STORAGE_PATH_REQUIRED"
	// ErrorStorageCacheLimitNegative: a cache limit is below zero.
	ErrorStorageCacheLimitNegative = "STORAGE_CACHE_LIMIT_NEGATIVE"
	// ErrorStorageTargetsRequired: the storage applies to no node, or one of
	// its targets names no node or label it can be read as.
	ErrorStorageTargetsRequired = "STORAGE_TARGETS_REQUIRED"
	// ErrorStorageProbeFailed: the storage could not be tested on a node, or
	// does not work there ({probe}, what the node found).
	ErrorStorageProbeFailed = "STORAGE_PROBE_FAILED"
)
