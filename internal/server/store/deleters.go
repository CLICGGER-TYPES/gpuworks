package store

// The deletion registry (ADR 0138 decision 7): one row per kind of
// resource, saying how its deletion runs and what it does to every table
// that holds its rows or points at it. Nothing reads it at run time; the
// tests hold the code to it: TestDeleteRegistryCoversEveryTable (every
// table has a fate), TestEveryDeleteFollowsTheRule (each set function runs
// as many statements for forty items as for one, refuses as registered,
// announces only after the commit and rolls back whole) and, in the api
// package, TestEveryDeleteRouteIsOnTheRule (every delete route is a row's).

// deleteForm is how a deletion runs (ADR 0138 decision 2).
type deleteForm string

const (
	// deleteImmediate: one write transaction decides and deletes.
	deleteImmediate deleteForm = "immediate"
	// deleteMarked: a transaction marks the root, its owner deletes the
	// children in chunks and the root last.
	deleteMarked deleteForm = "marked"
	// deleteInternal: no route deletes the resource on its own; it goes only
	// as part of another's deletion, through its set function.
	deleteInternal deleteForm = "internal"
)

// rowFate is what a deletion does to the rows of one table.
type rowFate string

const (
	// rowsDeleted: the rows go in the deletion's transaction.
	rowsDeleted rowFate = "deleted"
	// rowsUnlinked: the rows stay with their reference set to zero.
	rowsUnlinked rowFate = "unlinked"
	// rowsKept: the rows stay, for the reason given.
	rowsKept rowFate = "kept"
	// rowsRefuse: a row here keeps the resource; the deletion is refused
	// with the registered code unless the row goes with it (Cascades).
	rowsRefuse rowFate = "refuse"
)

// tableFate is what one deletion does to the rows of one table that point
// at what it deletes by one column, and why.
type tableFate struct {
	Table string
	// Column points at the deleted resource; empty for the root's own rows.
	Column string
	Fate   rowFate
	Why    string
}

// deleter is one row of the registry.
type deleter struct {
	// Resource names the kind of resource.
	Resource string
	Form     deleteForm
	// SetFunc is the one function that deletes a set of them in a
	// transaction (deleteXsTx); every path deletes through it.
	SetFunc string
	// Cascades are the resources whose set functions it calls.
	Cascades []string
	// Tables are the tables it touches or that point at the resource, by
	// column, the root first.
	Tables []tableFate
	// Refusals are the codes it refuses with.
	Refusals []string
	// Referrers is the referrer rule, in one sentence.
	Referrers string
	// ReapChunk is the most items an internal path deletes in one
	// transaction; zero when no internal path deletes a set of them.
	ReapChunk int
}

// deleters is the registry. A resource is added when its deletion follows
// the rule; until then its tables are on the pending list of
// TestDeleteRegistryCoversEveryTable.
var deleters = []deleter{
	{
		Resource: "community_release",
		Form:     deleteImmediate,
		SetFunc:  "deleteCommunityReleasesTx",
		Tables: []tableFate{
			{"community_releases", "", rowsDeleted, "a retired or unstaged version with no remaining references and its managed catalog spec"},
			{"community_copies", "current_local_release_id", rowsUnlinked, "retirement clears the pointer before collection, and the last release removes the empty copy"},
			{"community_operations", "object_id", rowsKept, "only the cancelled or expired stage goes away; other leases pin the release and idempotency receipts live until expiry"},
			{"private_origins", "local_release_id", rowsKept, "private derivatives pin their original version"},
			{"deployment_origins", "local_release_id", rowsKept, "deployment history pins the exact original after deletion"},
		},
		Referrers: "live deployments block copy retirement; active pointers, leases, private origins and deployment references keep the version",
	},
	{
		Resource: "node",
		Form:     deleteImmediate,
		SetFunc:  "deleteNodesTx",
		Cascades: []string{"deployment", "instance"},
		Tables: []tableFate{
			{"nodes", "", rowsDeleted, "the root"},
			{"gpus", "node_id", rowsDeleted, "the node's cards"},
			{"card_health_episodes", "node_id", rowsDeleted, "its cards' failure records"},
			{"model_files", "node_id", rowsDeleted, "its copies of models"},
			{"image_nodes", "node_id", rowsDeleted, "its image versions"},
			{"storage_nodes", "node_id", rowsDeleted, "its storage selection"},
			{"storage_node_states", "node_id", rowsDeleted, "its storage reports"},
			{"storage_cache_operations", "node_id", rowsDeleted, "its pending cache work, so no orphan triggers it later"},
			{"provider_bootstrap_tokens", "node_id", rowsDeleted, "the tokens that enrolled it"},
			{"node_ssh_credential", "node_id", rowsDeleted, "its SSH credentials"},
			{"network_attachments", "node_id", rowsDeleted, "its network attachments"},
			{"pstate_node_hold", "node_id", rowsDeleted, "the pushed holds of it, which no owner's push clears once it is gone; the owner's digest is left as it was, which is safe because node ids are never reused"},
			{"pstate_fleet_capacity_keep", "node_id", rowsDeleted, "the pushed capacity keeps of it, likewise"},
			{"pstate_notice_param", "entry", rowsDeleted, "the notice parameters of its holds (kind node_holds, entry its id)"},
			{"slurm_gpu_nodes", "name", rowsDeleted, "its row in its entry's last reported list, by name"},
			{"provider_instances", "node_id", rowsUnlinked, "the cloud instance it was stays its account's until released"},
			{"deleted_nodes", "uuid", rowsKept, "the tombstone the deletion writes: the name the node's history shows"},
			{"deployments", "node_ids", rowsRefuse, "a deployment that names it (node_id or node_ids) keeps it, unless every one is Idle and goes with it"},
			{"model_files", "removal_node_id", rowsRefuse, "an unconfirmed removal keeps the node that must confirm it"},
			{"model_files", "writer_node_id", rowsKept, "another node's or a shared storage's copy, which names the node that wrote it; the copy is not the node's"},
			{"model_files", "transfer_source_node_id", rowsKept, "a copy made from the node's storage; the copy is not the node's"},
			{"image_nodes", "source_node_id", rowsKept, "an image version another node pulled from it; the version is not the node's"},
			{"instances", "node_id", rowsRefuse, "an instance on it keeps it, unless it is only leaving and goes with it"},
			{"instance_events", "data", rowsKept, "history; retention removes it (RetentionSweep)"},
			{"instance_events", "node_uuid", rowsKept, "history names the node an instance sat on; a deleted node's name is read from deleted_nodes"},
			{"agent_upgrade_items", "node_uuid", rowsKept, "the record of an upgrade run, by node UUID"},
			{"terminal_sessions", "node_uuid", rowsKept, "the record of a terminal session, by node UUID"},
			{"retired_cache_dispositions", "node_uuid", rowsKept, "audit evidence for a retired node survives deletion; the node UUID is a historical snapshot"},
			{"network_test_runs", "nodes", rowsKept, "the record of a network test, which names nodes by UUID"},
			{"profiles", "node_id", rowsKept, "retired calibration rows, removed with their legacy models"},
			{"cloud_hosts", "node_uuid", rowsKept, "the cloud account's host, which the account's sync owns"},
			{"cloud_resource_leases", "node_uuid", rowsKept, "the cloud account's lease, released by the account's operation"},
			{"gpu_hourly", "node_uuid", rowsKept, "GPU utilization history by node UUID; retention removes it (RetainStats)"},
			{"gpu_daily", "node_uuid", rowsKept, "GPU utilization history by node UUID; retention removes it (RetainStats)"},
			{"gpu_node_hourly", "node_uuid", rowsKept, "GPU utilization history by node UUID; retention removes it (RetainStats)"},
			{"gpu_node_daily", "node_uuid", rowsKept, "GPU utilization history by node UUID; retention removes it (RetainStats)"},
			{"sched_card_hourly", "node_uuid", rowsKept, "scheduling card switch history by node UUID; retention removes it (RetainStats)"},
			{"sched_card_daily", "node_uuid", rowsKept, "scheduling card switch history by node UUID; retention removes it (RetainStats)"},
		},
		Refusals:  []string{"NODE_IN_USE", "NODE_DELETE_HAS_INSTANCES", "CACHE_DELETION_PENDING"},
		Referrers: "deployments that name the node and instances on it that are not only leaving refuse it; a model-file removal its agent has not confirmed refuses it",
		ReapChunk: NodeReapChunk,
	},
	{
		Resource: "deployment",
		// Marked deleting first; the controller deletes the row once its
		// instances are stopped.
		Form:     deleteMarked,
		SetFunc:  "deleteDeploymentsTx",
		Cascades: []string{"instance"},
		Tables: []tableFate{
			{"deployments", "", rowsDeleted, "the root"},
			{"deployment_node_requirements", "deployment_id", rowsDeleted, "its node requirements"},
			{"lifecycle_schedules", "deployment_id", rowsDeleted, "its schedules"},
			{"api_key_deployments", "deployment_id", rowsDeleted, "the grants of API keys scoped to it"},
			{"deleted_deployments", "id", rowsKept, "the names the deletion writes, for the usage and statistics it leaves"},
			{"deployment_origins", "deployment_id", rowsKept, "the deleted deployment's original release, effective parameters and artifact references remain part of its history"},
			{"usage_hourly", "deployment_id", rowsKept, "usage history; retention removes it"},
			{"usage_daily", "deployment_id", rowsKept, "usage history; retention removes it"},
			{"card_time_hourly", "deployment_id", rowsKept, "metered card time: written under the tenant and owner it was sampled with and never rewritten when the deployment goes (ADR 0103 decision 1); no retention removes it yet (ADR 0103 step 3)"},
			{"card_time_daily", "deployment_id", rowsKept, "metered card time: written under the tenant and owner it was sampled with and never rewritten when the deployment goes (ADR 0103 decision 1); no retention removes it yet (ADR 0103 step 3)"},
			{"quality_hourly", "deployment_id", rowsKept, "service quality history; retention removes it (RetainStats)"},
			{"quality_daily", "deployment_id", rowsKept, "service quality history; retention removes it (RetainStats)"},
			{"sched_deployment_hourly", "deployment_id", rowsKept, "scheduling activity history; retention removes it (RetainStats)"},
			{"sched_deployment_daily", "deployment_id", rowsKept, "scheduling activity history; retention removes it (RetainStats)"},
			{"model_files", "download_deployment_id", rowsKept, "says which service started or withdrew a download, which a deleted deployment's id still answers"},
			{"benchmark_runs", "deployment_id", rowsKept, "a benchmark's record outlives what it measured"},
		},
		Referrers: "the caller decides whether a deployment may go (its state, the route); the set function deletes the ones it is given",
	},
	{
		Resource: "instance",
		Form:     deleteInternal,
		SetFunc:  "deleteInstancesTx",
		Tables: []tableFate{
			{"instances", "", rowsDeleted, "the root"},
			{"instance_model_files", "instance_id", rowsDeleted, "its model-file reads"},
			{"instance_events", "instance_id", rowsKept, "history, with an INSTANCE_REMOVED event for the cards it held; retention removes it"},
		},
		Referrers: "nothing keeps an instance; its deployment or node decides",
	},
}

// DeleteResources names the resources in the registry, in order: the
// delete routes name theirs by these (the api package's
// TestEveryDeleteRouteIsOnTheRule).
func DeleteResources() []string {
	out := make([]string, len(deleters))
	for i, d := range deleters {
		out[i] = d.Resource
	}
	return out
}
