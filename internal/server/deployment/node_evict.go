package deployment

import (
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// NodeEvictStore reads a node, the instances on it and their deployments,
// drains the instances an eviction takes off and records it; *store.Store is
// one. It does not check the tenant: a node serves every tenant's
// deployments, and evicting it is a platform action on all of them.
type NodeEvictStore interface {
	NodeByUUID(uuid string) (*store.Node, error)
	InstancesForNode(nodeID uint) ([]store.Instance, error)
	GetDeployment(id uint) (*store.Deployment, error)
	InstancesForDeployment(depID uint) ([]store.Instance, error)
	TransitionInstances(depID uint, uuids []string, from []string, to, message string) error
	AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any)
}

// NodeEvictor is the use case of taking every replica off a cordoned or
// draining node now, without waiting for replacements: each generation with
// an instance there drains its leader (the gateway sends it nothing new and
// it is retired once idle), and the controller rebuilds the replica wherever
// it may run - a pool replica on another node, a named or pinned one once the
// node takes replicas again. It costs no replica a retry.
type NodeEvictor struct {
	store NodeEvictStore
	match UnitMatcher
}

// NewNodeEvictor is the node eviction over the store and the match of
// instances to replicas.
func NewNodeEvictor(st NodeEvictStore, match UnitMatcher) *NodeEvictor {
	return &NodeEvictor{store: st, match: match}
}

// Evict evicts the node and answers the leaders it set draining, sorted. Each
// is recorded as actor's order (nobody's when empty) on its deployment's
// timeline, in that deployment's tenant (ADR 0099 decision 2), whoever asked.
// A leader that moved on since it was read is passed over.
//
// It is KindNotFound when the node cannot be read and KindConflict for a
// schedulable node: evicting from it would only put the replicas back.
// Neither writes anything. Any other failure is KindInternal and may come
// after some leaders: each is a write of its own, and those evicted before it
// stay evicted.
func (e *NodeEvictor) Evict(uuid, actor string) ([]string, error) {
	node, err := e.store.NodeByUUID(uuid)
	if err != nil {
		return nil, notFound(err)
	}
	if node.Scheduling.TakesReplicas() {
		return nil, conflict(productError(messages.ErrorNodeSchedulable, "cordon or drain the node before evicting its replicas", nil))
	}
	insts, err := e.store.InstancesForNode(node.ID)
	if err != nil {
		return nil, internal(err)
	}
	byDeployment := map[uint][]string{}
	for _, inst := range insts {
		byDeployment[inst.DeploymentID] = append(byDeployment[inst.DeploymentID], inst.UUID)
	}
	evicted := []string{}
	for depID, uuids := range byDeployment {
		dep, err := e.store.GetDeployment(depID)
		if err != nil || dep.State != store.DeployActive {
			continue // gone, stopped or being deleted: nothing to rebuild
		}
		leaders, err := e.leadersOf(dep, uuids)
		if err != nil {
			return nil, internal(err)
		}
		for leader := range leaders {
			err := e.store.TransitionInstances(dep.ID, []string{leader}, store.ReplicaFillingStates(), proto.InstDraining, "evicted from node "+node.DisplayName())
			if errors.Is(err, store.ErrStateChanged) {
				continue
			}
			if err != nil {
				return nil, internal(err)
			}
			evicted = append(evicted, leader)
			e.record(dep, leader, node.UUID, actor)
		}
	}
	slices.Sort(evicted)
	return evicted, nil
}

// leadersOf is the leaders of the replicas of dep that uuids fill. A follower
// names its whole generation: a collective cannot lose one process.
func (e *NodeEvictor) leadersOf(dep *store.Deployment, uuids []string) (map[string]bool, error) {
	all, err := e.store.InstancesForDeployment(dep.ID)
	if err != nil {
		return nil, err
	}
	match, err := e.match(dep, all)
	if err != nil {
		return nil, err
	}
	leaders := map[string]bool{}
	for _, uuid := range uuids {
		if slot := match.SlotOf(uuid); slot != nil && slot.Inst != nil {
			leaders[slot.Inst.UUID] = true
		}
	}
	return leaders, nil
}

// record writes the eviction of a replica on its deployment's timeline.
func (e *NodeEvictor) record(dep *store.Deployment, leader, nodeUUID, actor string) {
	params := map[string]any{"instance": leader, "drain": true, "evicted_from": nodeUUID}
	if actor != "" {
		params["actor"] = actor
	}
	e.store.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindSchedule, store.EventReplicaRestarted, params)
}
