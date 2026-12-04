package store

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// RecoveryRows is what the rule of which failed instances the controller may
// still recover in place reads (planning.RecoverableByNode): active
// deployments that have a failed leader (a failed instance that is not a
// follower rank), all the instances of each, and the UUIDs of the nodes each
// lists, by node id. A deployment with no failed leader recovers nothing and
// is not in it.
//
// The rule cannot be a condition of the fleet query. It matches the
// instances to the deployment's units and launches by the unit key each
// instance recorded at launch (Instance.ScheduleExpl), and counts the
// launches refused for a taken port apart (Instance.RuntimeFailure); both are
// JSON snapshots that SQL does not look into (ADR 0032, the
// store_sql_json_lines budget). So the store reads these rows by typed
// columns and indexes, and the rule decodes them with their own types. The
// instances carry only the columns the rule reads
// (recoveryInstanceColumns).
type RecoveryRows struct {
	// Deployments are ordered by id.
	Deployments []Deployment
	// Instances are every instance of those deployments, followers included.
	Instances []Instance
	// NodeUUIDs are the UUIDs of the nodes the deployments list
	// (Deployment.NodeIDList) that exist, by id.
	NodeUUIDs map[uint]string
}

// RecoveryRule is the rule of which failed instances the controller may
// still recover in place, with the retry budget it is counted with.
type RecoveryRule struct {
	// Count counts, by node id, the failed replicas among rows the
	// controller may still start again with a rank on the node, with the
	// retry budget attempts (planning.RecoverableByNode). It reads nothing.
	Count func(rows RecoveryRows, attempts int) map[uint]int
	// Attempts is the retry budget the controller recovers with now
	// (controller.Retries.MaxAttempts).
	Attempts func() int
	// Returned is the ranks node replacement moved off a node and may put
	// back there, or put back and starts there again, past a scheduling
	// hold, until the unit runs on one node or the other, as of the
	// controller's last pass of each deployment
	// (controller.Retries.ReturnedRanks); nil counts none. Rows do not say
	// that a rank was moved: it is the controller's memory, answered only
	// while it runs, so only by the member that leads scheduling.
	Returned func() []ReturnedRank
}

// ReturnedRank is a rank of a deployment's unit that node replacement moved
// off its node (NodeUUID) and goes back there, or may: the move is undone
// when the node is back before the unit ran on its new node, and the
// controller then starts the rank there again, past a scheduling hold. From
// the move until the unit runs on one node or the other, the node may hold
// no instance of the unit.
type ReturnedRank struct {
	DeploymentID uint
	NodeUUID     string
}

// RecoveryCounts counts the recoverable instances of the fleet by node
// (NodeWork.RecoverableInstances) with its rule, and keeps each
// deployment's count with the version of the rows it was counted from
// (recoveryVersion). A read finds the deployments that have a failed leader
// and their versions by indexes, without reading their rows, and reads and
// counts again only those whose version moved, or whose count is older than
// maxAge; the others keep their count. So a deployment that keeps a failed
// replica it will never recover (its retry budget is spent, and the failed
// rows stay until an operator acts) costs one row of the version query per
// read, not a read of all its instances.
//
// The version moves with every write the store makes to the deployment or
// to any of its instances (updated_at, which every such write sets), with an
// instance added or removed, with a listed node removed, and with the retry
// budget. A write that moves none of them (one that leaves updated_at as it
// was, such as a migration's) is counted within maxAge, as the watch reads a
// write that publishes no instance event within maxAge.
//
// What it keeps is by deployment id and is dropped when the deployment no
// longer has a failed leader or is no longer active, so it holds at most the
// deployments that have one.
type RecoveryCounts struct {
	rule   RecoveryRule
	maxAge time.Duration
	// now is the clock the age of a count is measured with (elapsedClock;
	// a test sets its own).
	now func() time.Time

	// mu guards byDeployment. A read takes a copy, reads without the lock
	// and stores what it counted after: two reads at once may both count a
	// deployment, and the later store may keep an older version, which the
	// next read finds moved and counts again.
	mu           sync.Mutex
	byDeployment map[uint]recoveryCount
}

// NewRecoveryCounts is the count of recoverable instances with rule, each
// deployment's counted again at least once per maxAge.
func NewRecoveryCounts(rule RecoveryRule, maxAge time.Duration) *RecoveryCounts {
	return &RecoveryCounts{rule: rule, maxAge: maxAge, now: elapsedClock, byDeployment: map[uint]recoveryCount{}}
}

// recoveryVersion is what a deployment's count was counted from, read by
// recoveryVersionsQuery without reading the instances' columns into Go: the
// deployment row's last write, how many instances it has, the newest one's
// id, the latest write to any of them, the retry budget, and the listed
// nodes that exist ("id:uuid" joined).
type recoveryVersion struct {
	Updated    string
	Instances  int
	LastID     uint
	LastUpdate string
	Attempts   int
	Nodes      string
}

// recoveryCount is a deployment's count, by node id, and what it was counted
// from: its version, the node ids it lists, and when.
type recoveryCount struct {
	version recoveryVersion
	listed  []uint
	counts  map[uint]int
	at      time.Time
}

// recoveryRead is what one read found: every deployment's version, in id
// order, the rows of those to count again, and the nodes ranks were moved
// back to, by deployment.
type recoveryRead struct {
	attempts int
	versions []recoveryVersionRow
	nodes    map[uint]string
	recount  RecoveryRows
	kept     map[uint]recoveryCount
	returned map[uint][]uint
}

// recoveryVersionRow is a row of recoveryVersionsQuery. Its fields are its
// own, not an embedded recoveryVersion: GORM's Scan does not fill the fields
// of an unexported embedded struct, which would leave every version reading
// as its zero value (TestRecoveryVersionsReadEveryPart).
type recoveryVersionRow struct {
	ID         uint
	Updated    string
	Instances  int
	LastID     uint
	LastUpdate string
}

// version is the row's part of a deployment's version, with the retry
// budget attempts and the version of its listed nodes.
func (r recoveryVersionRow) version(attempts int, nodes string) recoveryVersion {
	return recoveryVersion{Updated: r.Updated, Instances: r.Instances, LastID: r.LastID, LastUpdate: r.LastUpdate, Attempts: attempts, Nodes: nodes}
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

// recoveryInstanceColumns are the instance columns the rule reads
// (planning.RecoverableAttempts: the unit match, the launches, the charged
// attempts and when each failed); recoveryInstanceSkipped are the others.
// Every column is one or the other (TestRecoveryReadsEveryColumnTheRuleNeeds).
var recoveryInstanceColumns = []string{
	"id", "uuid", "deployment_id", "node_id", "state", "gp_uindexes", "schedule_expl",
	"runtime_failure", "message", "failed_at", "dist_group", "n_nodes", "node_rank", "headless",
	"dist_attempt", "role", "created_at", "updated_at",
}

var recoveryInstanceSkipped = []string{
	"gpu_idents", "ports", "api_port", "container_id", "image", "image_digest_id", "spec",
	"runtime_observation", "runtime_observation_received_at", "measured", "direct_addr",
	"transcription_served", "phase", "progress", "bytes_done", "bytes_total", "rate_bps",
	"sleep_level", "sleep_residue_bytes", "l1_host_buffer_held", "wake_waiting_since", "sleep_held",
	"dist_role",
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

// recoveryNodesQuery selects the id and UUID of the nodes ids, by primary
// key.
func recoveryNodesQuery(ids []uint) (string, []any) {
	return `SELECT id, uuid FROM nodes WHERE id IN ?`, []any{ids}
}

// recoveryReturnedDeploymentsQuery selects which of the deployments ids are
// active, by primary key.
func recoveryReturnedDeploymentsQuery(ids []uint) (string, []any) {
	return `SELECT id FROM deployments WHERE id IN ? AND desired_state = ?`, []any{ids, DeployActive}
}

// recoveryReturnedNodesQuery selects the id and UUID of the nodes uuids, by
// the unique index on the UUID.
func recoveryReturnedNodesQuery(uuids []string) (string, []any) {
	return `SELECT id, uuid FROM nodes WHERE uuid IN ?`, []any{uuids}
}

// readReturned reads, inside tx, the nodes (ids) the rule's returned ranks
// name, by deployment: only of deployments that are active and nodes that
// exist. The ranks are few (one per rank of a lost node the controller
// moved, until its unit runs on one node or the other), so they are read
// every time, not kept.
func (c *RecoveryCounts) readReturned(tx *gorm.DB) (map[uint][]uint, error) {
	if c.rule.Returned == nil {
		return nil, nil
	}
	ranks := c.rule.Returned()
	if len(ranks) == 0 {
		return nil, nil
	}
	var deps []uint
	var uuids []string
	for _, r := range ranks {
		if !slices.Contains(deps, r.DeploymentID) {
			deps = append(deps, r.DeploymentID)
		}
		if !slices.Contains(uuids, r.NodeUUID) {
			uuids = append(uuids, r.NodeUUID)
		}
	}
	var active []uint
	query, args := recoveryReturnedDeploymentsQuery(deps)
	if err := tx.Raw(query, args...).Scan(&active).Error; err != nil {
		return nil, err
	}
	var named []struct {
		ID   uint
		UUID string
	}
	query, args = recoveryReturnedNodesQuery(uuids)
	if err := tx.Raw(query, args...).Scan(&named).Error; err != nil {
		return nil, err
	}
	ids := make(map[string]uint, len(named))
	for _, n := range named {
		ids[n.UUID] = n.ID
	}
	out := map[uint][]uint{}
	for _, r := range ranks {
		id := ids[r.NodeUUID]
		if id == 0 || !slices.Contains(active, r.DeploymentID) || slices.Contains(out[r.DeploymentID], id) {
			continue
		}
		out[r.DeploymentID] = append(out[r.DeploymentID], id)
	}
	return out, nil
}

// read reads, inside tx, the read transaction of the fleet query, so the
// versions, the rows and the active instances are one snapshot: the versions
// of every deployment with a failed leader, the UUIDs of the nodes their
// kept counts list, the rows of those to count again, and the nodes ranks
// were moved back to (readReturned). It counts nothing.
func (c *RecoveryCounts) read(tx *gorm.DB) (recoveryRead, error) {
	out := recoveryRead{attempts: c.rule.Attempts(), nodes: map[uint]string{}, kept: map[uint]recoveryCount{}}
	returned, err := c.readReturned(tx)
	if err != nil {
		return recoveryRead{}, err
	}
	out.returned = returned
	query, args := recoveryVersionsQuery()
	if err := tx.Raw(query, args...).Scan(&out.versions).Error; err != nil {
		return recoveryRead{}, err
	}
	if len(out.versions) == 0 {
		return out, nil
	}
	c.mu.Lock()
	kept := make(map[uint]recoveryCount, len(out.versions))
	for _, v := range out.versions {
		if prev, ok := c.byDeployment[v.ID]; ok {
			kept[v.ID] = prev
		}
	}
	c.mu.Unlock()

	now := c.now()
	var listed []uint
	for _, v := range out.versions {
		if prev, ok := kept[v.ID]; ok {
			listed = append(listed, prev.listed...)
		}
	}
	if err := readNodeUUIDs(tx, listed, out.nodes); err != nil {
		return recoveryRead{}, err
	}
	var recount []uint
	for _, v := range out.versions {
		prev, ok := kept[v.ID]
		if ok && prev.version == v.version(out.attempts, listedNodes(prev.listed, out.nodes)) && now.Sub(prev.at) < c.maxAge {
			out.kept[v.ID] = prev
			continue
		}
		recount = append(recount, v.ID)
	}
	if len(recount) == 0 {
		return out, nil
	}
	query, args = recoveryDeploymentsQuery(recount)
	if err := tx.Raw(query, args...).Scan(&out.recount.Deployments).Error; err != nil {
		return recoveryRead{}, err
	}
	query, args = recoveryInstancesQuery(recount)
	if err := tx.Raw(query, args...).Scan(&out.recount.Instances).Error; err != nil {
		return recoveryRead{}, err
	}
	listed = listed[:0]
	for i := range out.recount.Deployments {
		listed = append(listed, out.recount.Deployments[i].NodeIDList()...)
	}
	if err := readNodeUUIDs(tx, listed, out.nodes); err != nil {
		return recoveryRead{}, err
	}
	out.recount.NodeUUIDs = out.nodes
	return out, nil
}

// readNodeUUIDs adds to into the UUIDs of the nodes ids that exist and are
// not in it yet.
func readNodeUUIDs(tx *gorm.DB, ids []uint, into map[uint]string) error {
	var missing []uint
	for _, id := range ids {
		if _, ok := into[id]; !ok && id != 0 && !slices.Contains(missing, id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var named []struct {
		ID   uint
		UUID string
	}
	query, args := recoveryNodesQuery(missing)
	if err := tx.Raw(query, args...).Scan(&named).Error; err != nil {
		return err
	}
	for _, id := range missing {
		into[id] = "" // read, and not there
	}
	for _, n := range named {
		into[n.ID] = n.UUID
	}
	return nil
}

// listedNodes is the version of the listed nodes: "id:uuid" of each that
// exists, in the deployment's order.
func listedNodes(listed []uint, uuids map[uint]string) string {
	var b strings.Builder
	for _, id := range listed {
		if uuid := uuids[id]; uuid != "" {
			b.WriteString(strconv.FormatUint(uint64(id), 10))
			b.WriteByte(':')
			b.WriteString(uuid)
			b.WriteByte(',')
		}
	}
	return b.String()
}

// count counts what read found, after the read transaction ends: the kept
// counts as they are, each recounted deployment by the rule, which it then
// keeps; and it drops the deployments that are no longer read. A node a
// deployment's rank was moved back to counts once more for that deployment,
// unless the deployment's recoverable failures count there already (the
// controller then recovers the unit from the failure). It returns the
// recoverable instances by node id.
func (c *RecoveryCounts) count(read recoveryRead) map[uint]int {
	byDeployment := make(map[uint][]Instance, len(read.recount.Deployments))
	for _, inst := range read.recount.Instances {
		byDeployment[inst.DeploymentID] = append(byDeployment[inst.DeploymentID], inst)
	}
	versions := make(map[uint]recoveryVersionRow, len(read.versions))
	for _, v := range read.versions {
		versions[v.ID] = v
	}
	now := c.now()
	counted := make(map[uint]recoveryCount, len(read.versions))
	for id, kept := range read.kept {
		counted[id] = kept
	}
	for i := range read.recount.Deployments {
		dep := read.recount.Deployments[i]
		row, ok := versions[dep.ID]
		if !ok {
			continue
		}
		listed := dep.NodeIDList()
		version := row.version(read.attempts, listedNodes(listed, read.nodes))
		rows := RecoveryRows{Deployments: []Deployment{dep}, Instances: byDeployment[dep.ID], NodeUUIDs: read.nodes}
		counted[dep.ID] = recoveryCount{version: version, listed: listed, counts: c.rule.Count(rows, read.attempts), at: now}
	}

	c.mu.Lock()
	for id := range c.byDeployment {
		if _, ok := versions[id]; !ok {
			delete(c.byDeployment, id)
		}
	}
	for id, entry := range counted {
		c.byDeployment[id] = entry
	}
	c.mu.Unlock()

	out := map[uint]int{}
	for _, entry := range counted {
		for node, n := range entry.counts {
			out[node] += n
		}
	}
	for dep, nodes := range read.returned {
		for _, node := range nodes {
			if counted[dep].counts[node] == 0 {
				out[node]++
			}
		}
	}
	return out
}
