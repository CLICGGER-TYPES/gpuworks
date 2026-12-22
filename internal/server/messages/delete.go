package messages

// Refused deletions (ADR 0138 decision 4). A resource still used by others
// answers its own *_IN_USE code with the users by kind: per kind <kind>s,
// the users the caller may see ({id, name}, at most 20), <kind>_count, how
// many there are in every tenant, and, where the code offers deleting them
// together, deletable_with_<kind>s. The codes declared elsewhere keep their
// packages: SLURM_CLUSTER_*, KUBE_CLUSTER_HAS_NODES, IMAGE_IN_USE,
// PRIORITY_CLASS_IN_USE and the inference catalog's.
const (
	// ErrorNodeInUse: deployments use the node. Params deployments
	// [{id, name, state, instances}], deployment_count (count, the same
	// number, for older clients) and deletable_with_deployments.
	ErrorNodeInUse = "NODE_IN_USE"
	// ErrorNodeDeleteHasInstances: instances other than the ones only
	// leaving the node still run on it. Param instance_count.
	ErrorNodeDeleteHasInstances = "NODE_DELETE_HAS_INSTANCES"
	// ErrorNodeDeleteCacheBusy: the node's cache is being prepared for a
	// launch or cleaned; retry the deletion later.
	ErrorNodeDeleteCacheBusy = "NODE_DELETE_CACHE_BUSY"
	// ErrorNodeDeleteSSHRequired: the node has no saved SSH credential to
	// uninstall its agent with.
	ErrorNodeDeleteSSHRequired = "NODE_DELETE_SSH_REQUIRED"
	// ErrorNodeUninstallUnconfirmed: uninstalling the agent over SSH was
	// not confirmed; the node and its credential stay. Param detail.
	ErrorNodeUninstallUnconfirmed = "NODE_UNINSTALL_UNCONFIRMED"
	// ErrorNodeDeleteCleanupFailed: the agent was uninstalled, but the
	// node's records could not be removed. Param detail.
	ErrorNodeDeleteCleanupFailed = "NODE_DELETE_CLEANUP_FAILED"
	// ErrorModelInUse: deployments name the model. Params as NODE_IN_USE.
	ErrorModelInUse = "MODEL_IN_USE"
	// ErrorStorageInUse: deployments read from the storage or are limited
	// to it, or live instances read its files. Params deployments
	// [{id, name}], deployment_count, instances [{id, name}] (the instance's
	// UUID and its deployment's name) and instance_count.
	ErrorStorageInUse = "STORAGE_IN_USE"
	// ErrorStorageIsDefault: the default storage cannot be deleted until
	// another storage is set as the default.
	ErrorStorageIsDefault = "STORAGE_IS_DEFAULT"
	// ErrorProviderInUse: the cloud account still has linked nodes or
	// resource leases not confirmed released. Param reason: linked_nodes or
	// unreleased_leases.
	ErrorProviderInUse = "PROVIDER_IN_USE"
	// ErrorBenchmarkActive: the evaluation has not finished; cancel it
	// before deleting it.
	ErrorBenchmarkActive = "BENCHMARK_ACTIVE"
	// ErrorCacheDeletionPending: a node has not confirmed the deletion of a
	// cached model copy; retry the cache cleanup first.
	ErrorCacheDeletionPending = "CACHE_DELETION_PENDING"
	// ErrorStateChanged: what the request acts on changed between its read
	// and its write (a deployment it was to delete went meanwhile); read it
	// again and retry.
	ErrorStateChanged = "STATE_CHANGED"
	// ErrorImageInUse: deployments name the image, unfinished instances
	// run it or models are bound to it. Params deployment_count,
	// instance_count and model_count.
	ErrorImageInUse = "IMAGE_IN_USE"
	// ErrorKubeClusterHasNodes: the cluster still has nodes; remove them
	// first. Param node_count.
	ErrorKubeClusterHasNodes = "KUBE_CLUSTER_HAS_NODES"
)
