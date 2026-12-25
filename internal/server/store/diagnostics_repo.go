package store

import (
	"context"
	"errors"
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

// SuggestScope recommends deployments and nodes to include in a new diagnostics
// collection based on recent failures and active deployments since the given
// timestamp. Recently failed deployments take precedence; when every deployment
// is healthy, recently active or running deployments are chosen instead. Nodes
// associated with the selected deployments come first, followed by other nodes
// with recent deployment activity, bounded by maxNodes.
func (r *DiagnosticsRepo) SuggestScope(_ context.Context, since time.Time, maxDeployments, maxNodes int) (diagnostics.SuggestedScope, error) {
	if r == nil || r.st == nil {
		return diagnostics.SuggestedScope{}, errNilDiagnosticsStore
	}
	if maxDeployments <= 0 {
		maxDeployments = diagnostics.MaxBundleInstances
	}
	if maxNodes <= 0 {
		maxNodes = diagnostics.MaxBundleNodes
	}

	existingDeps := map[uint]bool{}
	var depRows []Deployment
	if err := acrossTenants(r.st.reader()).db.Select("id").Find(&depRows).Error; err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	for _, d := range depRows {
		existingDeps[d.ID] = true
	}
	nodeUUIDByID := map[uint]string{}
	existingNodes := map[string]bool{}
	var nodeRows []Node
	if err := r.st.reader().Select("id, uuid").Find(&nodeRows).Error; err == nil {
		for _, n := range nodeRows {
			nodeUUIDByID[n.ID] = n.UUID
			existingNodes[n.UUID] = true
		}
	}

	var (
		failedDeps  []uint
		activeDeps  []uint
		depNodes    = map[uint][]string{}
		recentNodes []string
		seenFailed  = map[uint]bool{}
		seenActive  = map[uint]bool{}
		seenNode    = map[string]bool{}
		addFailedDep = func(id uint) {
			if id == 0 || !existingDeps[id] || seenFailed[id] {
				return
			}
			seenFailed[id] = true
			failedDeps = append(failedDeps, id)
		}
		addActiveDep = func(id uint) {
			if id == 0 || !existingDeps[id] || seenActive[id] {
				return
			}
			seenActive[id] = true
			activeDeps = append(activeDeps, id)
		}
		addDepNode = func(depID uint, nodeUUID string) {
			if depID == 0 || nodeUUID == "" || !existingNodes[nodeUUID] {
				return
			}
			if !slices.Contains(depNodes[depID], nodeUUID) {
				depNodes[depID] = append(depNodes[depID], nodeUUID)
			}
		}
		addRecentNode = func(nodeUUID string) {
			if nodeUUID == "" || !existingNodes[nodeUUID] || seenNode[nodeUUID] {
				return
			}
			seenNode[nodeUUID] = true
			recentNodes = append(recentNodes, nodeUUID)
		}
	)

	// 1. Current instances (newest updated first): failed instances mark their
	// deployments as failed; running/active ones provide the healthy fallback
	// and active nodes.
	var instances []Instance
	if err := acrossTenants(r.st.reader()).db.
		Select("deployment_id, node_id, state").
		Where("state IN ?", []string{
			proto.InstFailed, proto.InstStarting, proto.InstPulling,
			proto.InstPending, proto.InstRunning,
		}).
		Order("updated_at desc").
		Limit(500).
		Find(&instances).Error; err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	for _, inst := range instances {
		nodeUUID := nodeUUIDByID[inst.NodeID]
		addDepNode(inst.DeploymentID, nodeUUID)
		addRecentNode(nodeUUID)
		if inst.State == proto.InstFailed {
			addFailedDep(inst.DeploymentID)
		}
		addActiveDep(inst.DeploymentID)
	}

	// 2. Recent events in [since, now] (newest first, bounded): capture
	// deployments whose failed instances were already rebuilt/removed and the
	// nodes where recent deployments ran.
	var events []InstanceEvent
	if err := acrossTenants(r.st.reader()).db.
		Select("deployment_id, node_uuid, code, data").
		Where("created_at >= ?", since).
		Order("id desc").
		Limit(snapshotEventsPerScope).
		Find(&events).Error; err != nil {
		return diagnostics.SuggestedScope{}, err
	}
	for _, ev := range events {
		addDepNode(ev.DeploymentID, ev.NodeUUID)
		addRecentNode(ev.NodeUUID)
		if ev.Code == "REPLICA_REBUILT" || strings.Contains(ev.Data, `"failure"`) {
			addFailedDep(ev.DeploymentID)
		}
		if ev.DeploymentID > 0 {
			addActiveDep(ev.DeploymentID)
		}
	}

	chosenDeps := make([]uint, 0, maxDeployments)
	chosenFailed := make([]uint, 0, len(failedDeps))
	if len(failedDeps) > 0 {
		limit := min(len(failedDeps), maxDeployments)
		chosenDeps = append(chosenDeps, failedDeps[:limit]...)
		chosenFailed = append(chosenFailed, failedDeps[:limit]...)
	} else {
		limit := min(len(activeDeps), maxDeployments)
		chosenDeps = append(chosenDeps, activeDeps[:limit]...)
	}

	chosenNodes := make([]string, 0, maxNodes)
	pickedNode := map[string]bool{}
	pickNode := func(uuid string) {
		if uuid == "" || pickedNode[uuid] || len(chosenNodes) >= maxNodes {
			return
		}
		pickedNode[uuid] = true
		chosenNodes = append(chosenNodes, uuid)
	}
	for _, depID := range chosenDeps {
		for _, uuid := range depNodes[depID] {
			pickNode(uuid)
		}
	}
	for _, uuid := range recentNodes {
		pickNode(uuid)
	}

	return diagnostics.SuggestedScope{
		WindowSeconds:       int(diagnostics.SuggestedScopeWindow.Seconds()),
		DeploymentIDs:       chosenDeps,
		FailedDeploymentIDs: chosenFailed,
		NodeUUIDs:           chosenNodes,
	}, nil
}
