package store

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The raw SQL of the cross-tenant handle's call sites that read whole tables
// of every tenant for the fleet (ADR 0099 decision 6): only the listed
// functions that issue it through acrossTenants run these statements, and
// the tests read their query plans. They live here, beside the handle, so
// the static measure of ADR 0094 decision 5 (store_tenant_tables_outside_handles)
// does not count their text as statements outside a handle.

// eventNodeRefsQuery is EventNodeRefs' one read: the nodes by UUID, then
// the instances' nodes.
const eventNodeRefsQuery = `SELECT '' AS instance, uuid, name, hostname FROM nodes WHERE uuid IN (?)
UNION ALL
SELECT instances.uuid AS instance, nodes.uuid, nodes.name, nodes.hostname
FROM instances JOIN nodes ON nodes.id = instances.node_id WHERE instances.uuid IN (?)`

// nodeFleetWorkQuery reads every node's hold facts and active instances in
// one statement: the nodes in id order (the primary key, so no sort), each
// with a count of its instances looked up by idx_instances_node_id
// (TestNodeWorkQueryPlans).
func nodeFleetWorkQuery() (string, []any) {
	where, args := activeInstanceWhere()
	return `SELECT nodes.id, nodes.uuid, nodes.created_at, nodes.gpu_count, nodes.gpu_vendor, nodes.kube_cluster_id,
	(SELECT COUNT(*) FROM instances WHERE instances.node_id = nodes.id AND ` + where + `) AS active_instances
	FROM nodes ORDER BY nodes.id`, args
}

// busyNodesQuery reads the nodes that have an active instance: the nodes
// in id order, each with an index lookup of its instances that stops at the
// first active one (TestNodeWorkQueryPlans). A deleted node is not in it.
func busyNodesQuery() (string, []any) {
	where, args := activeInstanceWhere()
	return `SELECT nodes.id FROM nodes WHERE EXISTS (SELECT 1 FROM instances WHERE instances.node_id = nodes.id AND ` + where + `)`, args
}

// recoveryVersionsQuery selects the active deployments that have a failed
// leader, in id order, with their versions: the failed instances found
// through idx_instances_state, each deployment by its primary key, and each
// one's instances counted through idx_instances_deployment_id
// (TestNodeWorkQueryPlans). A row whose headless column was never written
// reads as a leader, as it does in Go.
func recoveryVersionsQuery() (string, []any) {
	return `SELECT deployments.id AS id, COALESCE(CAST(deployments.updated_at AS TEXT), '') AS updated,
	(SELECT COUNT(*) FROM instances WHERE instances.deployment_id = deployments.id) AS instances,
	(SELECT COALESCE(MAX(instances.id), 0) FROM instances WHERE instances.deployment_id = deployments.id) AS last_id,
	(SELECT COALESCE(CAST(MAX(instances.updated_at) AS TEXT), '') FROM instances WHERE instances.deployment_id = deployments.id) AS last_update
	FROM deployments WHERE deployments.desired_state = ? AND deployments.id IN
	(SELECT deployment_id FROM instances WHERE state = ? AND headless IS NOT ?) ORDER BY deployments.id`,
		[]any{DeployActive, proto.InstFailed, true}
}

// recoveryInstancesQuery selects the columns the rule reads of every
// instance of the deployments ids, each deployment's through
// idx_instances_deployment_id.
func recoveryInstancesQuery(ids []uint) (string, []any) {
	return `SELECT ` + strings.Join(recoveryInstanceColumns, ", ") + ` FROM instances WHERE deployment_id IN ?`, []any{ids}
}

// recoveryDeploymentsQuery selects the deployments ids, by primary key.
func recoveryDeploymentsQuery(ids []uint) (string, []any) {
	return `SELECT * FROM deployments WHERE id IN ? ORDER BY id`, []any{ids}
}

// recoveryReturnedDeploymentsQuery selects which of the deployments ids are
// active, by primary key.
func recoveryReturnedDeploymentsQuery(ids []uint) (string, []any) {
	return `SELECT id FROM deployments WHERE id IN ? AND desired_state = ?`, []any{ids, DeployActive}
}

// sharingDeploymentVersionsQuery selects the deployments that share cards by
// yield policy (sharingDeploymentWhere), in id order, each with what tells
// that its row was written since it was last read: its updated_at as stored.
// None of a deployment's other columns is read into Go.
func sharingDeploymentVersionsQuery() (string, []any) {
	where, args := sharingDeploymentWhere()
	return `SELECT deployments.id AS id, COALESCE(CAST(deployments.updated_at AS TEXT), '') AS updated FROM deployments WHERE ` + where + ` ORDER BY deployments.id`, args
}

// sharingInstanceVersionsQuery selects, for every instance of a deployment
// that shares cards by yield policy (sharingDeploymentWhere, the rows of
// SharingDeployments), what tells that its row was written since it was last
// read: its id, its deployment and its updated_at as stored. Each
// deployment's instances are found through idx_instances_deployment_id, in
// no order, and none of an instance's other columns is read
// (TestKeptInstancesQueryPlans). The statement is the same every time: it
// names no deployment, so its length does not grow with the fleet.
func sharingInstanceVersionsQuery() (string, []any) {
	where, args := sharingDeploymentWhere()
	return `SELECT instances.id AS id, instances.deployment_id AS deployment_id, COALESCE(CAST(instances.updated_at AS TEXT), '') AS updated
	FROM deployments JOIN instances ON instances.deployment_id = deployments.id WHERE ` + where, args
}

// instancesByIDQuery selects the instances ids, by primary key.
func instancesByIDQuery(ids []uint) (string, []any) {
	return `SELECT * FROM instances WHERE id IN ?`, []any{ids}
}
