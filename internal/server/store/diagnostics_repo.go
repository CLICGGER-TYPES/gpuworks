package store

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
)

var errNilDiagnosticsStore = errors.New("diagnostics store is nil")

// snapshotEventsPerScope bounds the events per deployment read for a
// diagnostics bundle snapshot.
const snapshotEventsPerScope = 5000

// DiagnosticsRepo adapts *Store for diagnostics debug session records, scope
// checks, and collection snapshots without leaking GORM entities into
// diagnostics.
type DiagnosticsRepo struct {
	st *Store
}

// DiagnosticsRepo returns the store-backed repository for diagnostics.
func (s *Store) DiagnosticsRepo() *DiagnosticsRepo {
	if s == nil {
		return nil
	}
	return &DiagnosticsRepo{st: s}
}

var (
	_ diagnostics.Records       = (*DiagnosticsRepo)(nil)
	_ diagnostics.Scope         = (*DiagnosticsRepo)(nil)
	_ diagnostics.SnapshotStore = (*DiagnosticsRepo)(nil)
)

func (r *DiagnosticsRepo) OpenDebugSession(ctx context.Context, rec diagnostics.SessionRecord) error {
	if r == nil || r.st == nil {
		return errNilDiagnosticsStore
	}
	return r.st.OpenDebugSession(ctx, DebugSessionRecord{
		ID: rec.ID, StartedBy: rec.StartedBy, StartedAt: rec.StartedAt, Until: rec.Until,
	})
}

func (r *DiagnosticsRepo) EndDebugSession(ctx context.Context, id string, reason diagnostics.EndReason, at time.Time) error {
	if r == nil || r.st == nil {
		return errNilDiagnosticsStore
	}
	return r.st.EndDebugSession(ctx, id, string(reason), at)
}

func (r *DiagnosticsRepo) EndOpenDebugSessions(ctx context.Context, keep string, reason diagnostics.EndReason, at time.Time) ([]string, error) {
	if r == nil || r.st == nil {
		return nil, errNilDiagnosticsStore
	}
	return r.st.EndOpenDebugSessions(ctx, keep, string(reason), at)
}

func (r *DiagnosticsRepo) LastDebugSession(ctx context.Context) (diagnostics.SessionRecord, bool, error) {
	if r == nil || r.st == nil {
		return diagnostics.SessionRecord{}, false, errNilDiagnosticsStore
	}
	rec, ok, err := r.st.LastDebugSession(ctx)
	if !ok || err != nil {
		return diagnostics.SessionRecord{}, ok, err
	}
	return diagnostics.SessionRecord{
		ID: rec.ID, StartedBy: rec.StartedBy, StartedAt: rec.StartedAt,
		Until: rec.Until, Ended: diagnostics.EndReason(rec.Ended), EndedAt: rec.EndedAt,
	}, true, nil
}

// DeploymentNodes are the nodes the deployments' instances are on: one read
// per deployment, bounded by what an administrator picks.
func (r *DiagnosticsRepo) DeploymentNodes(ids []uint) ([]string, error) {
	if r == nil || r.st == nil {
		return nil, errNilDiagnosticsStore
	}
	seen := map[uint]bool{}
	var out []string
	for _, id := range ids {
		instances, err := r.st.InstancesForDeployment(id)
		if err != nil {
			return nil, err
		}
		for _, inst := range instances {
			if inst.NodeID == 0 || seen[inst.NodeID] {
				continue
			}
			seen[inst.NodeID] = true
			if node, err := r.st.NodeByID(inst.NodeID); err == nil {
				out = append(out, node.UUID)
			}
		}
	}
	return out, nil
}

func (r *DiagnosticsRepo) UnknownDeployment(ids []uint) (uint, bool) {
	if r == nil || r.st == nil {
		if len(ids) > 0 {
			return ids[0], true
		}
		return 0, false
	}
	for _, id := range ids {
		if _, err := r.st.GetDeployment(id); err != nil {
			return id, true
		}
	}
	return 0, false
}

func (r *DiagnosticsRepo) UnknownNode(uuids []string) (string, bool) {
	if r == nil || r.st == nil {
		if len(uuids) > 0 {
			return uuids[0], true
		}
		return "", false
	}
	for _, uuid := range uuids {
		if _, err := r.st.NodeByUUID(uuid); err != nil {
			return uuid, true
		}
	}
	return "", false
}

func (r *DiagnosticsRepo) InstanceNodes(uuids []string) ([]string, error) {
	if r == nil || r.st == nil {
		return nil, errNilDiagnosticsStore
	}
	var out []string
	for _, uuid := range uuids {
		inst, err := r.st.InstanceByUUID(uuid)
		if err != nil || inst.NodeID == 0 {
			continue
		}
		if node, err := r.st.NodeByID(inst.NodeID); err == nil {
			out = append(out, node.UUID)
		}
	}
	return out, nil
}

func (r *DiagnosticsRepo) DeploymentInstances(ids []uint) ([]string, error) {
	if r == nil || r.st == nil {
		return nil, errNilDiagnosticsStore
	}
	var out []string
	for _, id := range ids {
		instances, err := r.st.InstancesForDeployment(id)
		if err != nil {
			return nil, err
		}
		for _, inst := range instances {
			out = append(out, inst.UUID)
		}
	}
	return out, nil
}

// DeploymentStartup is when the deployment was created and the instances it
// has, each with its node.
func (r *DiagnosticsRepo) DeploymentStartup(id uint) (diagnostics.StartupRecords, error) {
	if r == nil || r.st == nil {
		return diagnostics.StartupRecords{}, errNilDiagnosticsStore
	}
	dep, err := r.st.GetDeployment(id)
	if err != nil {
		return diagnostics.StartupRecords{}, err
	}
	instances, err := r.st.InstancesForDeployment(id)
	if err != nil {
		return diagnostics.StartupRecords{}, err
	}
	out := diagnostics.StartupRecords{CreatedAt: dep.CreatedAt}
	for _, inst := range instances {
		started := diagnostics.StartupInstance{UUID: inst.UUID, State: inst.State, CreatedAt: inst.CreatedAt}
		if node, err := r.st.NodeByID(inst.NodeID); err == nil {
			started.NodeUUID = node.UUID
		}
		out.Instances = append(out.Instances, started)
	}
	return out, nil
}

// EventInstances are the instances the deployment's events in the window
// name, the latest first: an instance's events outlive its row.
func (r *DiagnosticsRepo) EventInstances(id uint, from, to time.Time, limit int) ([]diagnostics.StartupInstance, error) {
	if r == nil || r.st == nil {
		return nil, errNilDiagnosticsStore
	}
	events, err := r.st.deploymentEventsIn(id, EventWindow{Since: from, Until: to})
	if err != nil {
		return nil, err
	}
	var out []diagnostics.StartupInstance
	seen := map[string]bool{}
	for i := len(events) - 1; i >= 0 && len(out) < limit; i-- {
		if e := events[i]; e.InstanceUUID != "" && !seen[e.InstanceUUID] {
			seen[e.InstanceUUID] = true
			out = append(out, diagnostics.StartupInstance{UUID: e.InstanceUUID, NodeUUID: e.NodeUUID})
		}
	}
	return out, nil
}

// deploymentEventsIn is the latest snapshotEventsPerScope events of the
// deployment in the window, oldest first.
func (s *Store) deploymentEventsIn(id uint, window EventWindow) ([]InstanceEvent, error) {
	scope, args, empty, err := s.deploymentTimelineScope(id, window)
	if err != nil || empty {
		return nil, err
	}
	var events []InstanceEvent
	err = acrossTenants(s.reader()).db.Where(scope, args...).Order("id desc").Limit(snapshotEventsPerScope).Find(&events).Error
	slices.Reverse(events)
	return events, err
}

// SnapshotRecords collects the database documents for a diagnostics bundle
// snapshot and returns the sorted deployment IDs covered by the scope.
func (r *DiagnosticsRepo) SnapshotRecords(_ context.Context, scope diagnostics.SnapshotScope) (map[string]any, []uint, error) {
	if r == nil || r.st == nil {
		return nil, nil, errNilDiagnosticsStore
	}
	docs := map[string]any{}
	nodes, err := r.st.ListNodes()
	if err != nil {
		return nil, nil, err
	}
	docs["nodes"] = nodes

	deployments := map[uint]bool{}
	for _, id := range scope.DeploymentIDs {
		deployments[id] = true
	}
	instances := []Instance{}
	for _, uuid := range scope.InstanceUUIDs {
		if inst, err := r.st.InstanceByUUID(uuid); err == nil {
			instances = append(instances, *inst)
			deployments[inst.DeploymentID] = true
		}
	}
	docs["instances"] = instances
	deps := []Deployment{}
	events := []InstanceEvent{}
	depIDs := make([]uint, 0, len(deployments))
	for id := range deployments {
		depIDs = append(depIDs, id)
	}
	sort.Slice(depIDs, func(i, j int) bool { return depIDs[i] < depIDs[j] })
	for _, id := range depIDs {
		if dep, err := r.st.GetDeployment(id); err == nil {
			deps = append(deps, *dep)
		}
		rows, err := r.st.deploymentEventsIn(id, EventWindow{Since: scope.From, Until: scope.To})
		if err != nil {
			return nil, nil, err
		}
		events = append(events, rows...)
	}
	docs["deployments"] = deps
	docs["events"] = events

	images := map[string][]ImageNode{}
	modelFiles := map[string][]ModelFile{}
	for _, uuid := range scope.NodeUUIDs {
		node, err := r.st.NodeByUUID(uuid)
		if err != nil {
			continue
		}
		rows, err := r.st.ImageNodesForNode(node.ID)
		if err == nil {
			images[uuid] = rows
		}
		if files, err := r.st.ModelFilesForNode(node.ID); err == nil {
			modelFiles[uuid] = files
		}
	}
	docs["image_nodes"] = images
	// A shared storage's rows belong to no node.
	if files, err := r.st.ModelFilesForNode(0); err == nil {
		modelFiles["shared"] = files
	}
	docs["model_files"] = modelFiles
	if catalog, err := r.st.ListImages(); err == nil {
		docs["images"] = catalog
	}
	if storages, err := r.st.ListStorages(); err == nil {
		docs["storages"] = storages
	}
	if settings, err := r.st.AllSettings(); err == nil {
		docs["settings"] = settings
	}
	return docs, depIDs, nil
}

// The bounds of what a scope suggestion reads: instances per state, and events.
const (
	suggestInstancesPerState = 500
	suggestEvents            = 5000
)

// suggestFailureCodes are the events that say a deployment failed without
// carrying the failure itself.
var suggestFailureCodes = map[string]bool{
	EventReplicaRebuilt:          true,
	EventUnitRetryExhausted:      true,
	EventDeploymentUnschedulable: true,
}

// SuggestScope recommends deployments and nodes to include in a new diagnostics
// collection based on recent failures and active deployments since the given
// timestamp. Recently failed deployments take precedence; when every deployment
// is healthy, recently active or running deployments are chosen instead. The
// deployments chosen have at most maxInstances instances together, which is
// what one collection reads. Nodes associated with the selected deployments
// come first, followed by other nodes with recent deployment activity, bounded
// by maxNodes.
func (r *DiagnosticsRepo) SuggestScope(ctx context.Context, since time.Time, maxInstances, maxNodes int) (diagnostics.SuggestedScope, error) {
	if r == nil || r.st == nil {
		return diagnostics.SuggestedScope{}, errNilDiagnosticsStore
	}
	db := acrossTenants(r.st.reader()).db.WithContext(ctx)

	// Current instances, newest first within a state: each state is one range
	// of its index, already in id order.
	var instances []Instance
	for _, state := range []string{proto.InstFailed, proto.InstStarting, proto.InstPulling, proto.InstPending, proto.InstRunning} {
		var rows []Instance
		if err := db.Select("deployment_id, node_id, state").Where("state = ?", state).
			Order("id desc").Limit(suggestInstancesPerState).Find(&rows).Error; err != nil {
			return diagnostics.SuggestedScope{}, err
		}
		instances = append(instances, rows...)
	}
	// Recent events, newest first: deployments whose failed instances were
	// already rebuilt or removed, and the nodes they ran on.
	// The ids the window can hold bound the read; the times decide.
	window, err := r.st.ResolveEventWindow(EventWindow{Since: since})
	if err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	var events []InstanceEvent
	if !window.empty {
		if err := db.Select("deployment_id, node_uuid, code, data").Where("id >= ? AND created_at >= ?", window.ids.from, since.UTC()).
			Order("id desc").Limit(suggestEvents).Find(&events).Error; err != nil {
			return diagnostics.SuggestedScope{}, err
		}
	}

	c := newScopeCandidates()
	nodeIDs := map[uint]bool{}
	for _, inst := range instances {
		nodeIDs[inst.NodeID] = true
	}
	nodeUUIDByID, err := r.st.nodeUUIDsByID(ctx, slices.Collect(maps.Keys(nodeIDs)))
	if err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	for _, inst := range instances {
		c.add(inst.DeploymentID, nodeUUIDByID[inst.NodeID], inst.State == proto.InstFailed)
	}
	for _, ev := range events {
		c.add(ev.DeploymentID, ev.NodeUUID, suggestFailureCodes[ev.Code] || strings.Contains(ev.Data, `"`+eventFailureParam+`"`))
	}

	// Events outlive their deployment and node: keep the ones that exist.
	var deployments []uint
	if err := db.Model(&Deployment{}).Where("id IN ?", c.active).Pluck("id", &deployments).Error; err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	var nodes []string
	if err := r.st.reader().WithContext(ctx).Model(&Node{}).Where("uuid IN ?", c.nodes).Pluck("uuid", &nodes).Error; err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	var counts []struct {
		DeploymentID uint
		N            int
	}
	if err := db.Model(&Instance{}).Select("deployment_id, count(*) AS n").Where("deployment_id IN ?", deployments).
		Group("deployment_id").Scan(&counts).Error; err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	instanceCount := make(map[uint]int, len(deployments))
	for _, id := range deployments {
		instanceCount[id] = 0
	}
	for _, row := range counts {
		instanceCount[row.DeploymentID] = row.N
	}

	out := diagnostics.SuggestedScope{
		WindowSeconds: int(diagnostics.SuggestedScopeWindow.Seconds()),
		FailedDeploymentIDs: slices.DeleteFunc(slices.Clone(c.failed), func(id uint) bool {
			_, exists := instanceCount[id]
			return !exists
		}),
	}
	// A failed deployment too large for one collection is still named and its
	// nodes still come first; healthy deployments do not take its place.
	source := out.FailedDeploymentIDs
	if len(source) > 0 {
		out.DeploymentIDs = chooseDeployments(source, instanceCount, maxInstances)
	} else {
		source = c.active
		out.DeploymentIDs = chooseDeployments(c.active, instanceCount, maxInstances)
	}
	existing := make(map[string]bool, len(nodes))
	for _, uuid := range nodes {
		existing[uuid] = true
	}
	var ordered []string
	for _, id := range slices.Concat(out.DeploymentIDs, source) {
		ordered = append(ordered, c.depNodes[id]...)
	}
	for _, uuid := range append(ordered, c.nodes...) {
		if len(out.NodeUUIDs) >= maxNodes {
			break
		}
		if existing[uuid] {
			delete(existing, uuid)
			out.NodeUUIDs = append(out.NodeUUIDs, uuid)
		}
	}
	return out, nil
}

// scopeCandidates are the deployments and nodes a suggestion chooses from, in
// the order they were first seen.
type scopeCandidates struct {
	failed, active []uint
	nodes          []string
	depNodes       map[uint][]string
	seenFailed     map[uint]bool
	seenActive     map[uint]bool
	seenNode       map[string]bool
}

func newScopeCandidates() *scopeCandidates {
	return &scopeCandidates{depNodes: map[uint][]string{}, seenFailed: map[uint]bool{}, seenActive: map[uint]bool{}, seenNode: map[string]bool{}}
}

func (c *scopeCandidates) add(deployment uint, node string, failed bool) {
	if node != "" && !c.seenNode[node] {
		c.seenNode[node] = true
		c.nodes = append(c.nodes, node)
	}
	if deployment == 0 {
		return
	}
	if !c.seenActive[deployment] {
		c.seenActive[deployment] = true
		c.active = append(c.active, deployment)
	}
	if failed && !c.seenFailed[deployment] {
		c.seenFailed[deployment] = true
		c.failed = append(c.failed, deployment)
	}
	if node != "" && !slices.Contains(c.depNodes[deployment], node) {
		c.depNodes[deployment] = append(c.depNodes[deployment], node)
	}
}

// chooseDeployments takes the candidates that exist (the ones instanceCount
// has) in order, as many as fit in maxInstances; a deployment without an
// instance row counts as one, for the removed instance its events name.
func chooseDeployments(candidates []uint, instanceCount map[uint]int, maxInstances int) []uint {
	var out []uint
	left := maxInstances
	for _, id := range candidates {
		n, exists := instanceCount[id]
		if n = max(n, 1); !exists || n > left {
			continue
		}
		left -= n
		out = append(out, id)
	}
	return out
}

func (s *Store) nodeUUIDsByID(ctx context.Context, ids []uint) (map[uint]string, error) {
	var rows []Node
	if err := s.reader().WithContext(ctx).Select("id, uuid").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint]string, len(rows))
	for _, n := range rows {
		out[n.ID] = n.UUID
	}
	return out, nil
}
