package deployment

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// What a drain does with a replica on the node (dto.NodeReplica).
const (
	drainPool   = "pool"
	drainPinned = "pinned"
	drainNamed  = "named"
)

// NodeReplicasStore reads a node, the instances on it, and of their
// deployments what says whether a drain moves them and how it goes;
// *store.Store is one. It does not check the tenant: a node serves every
// tenant's deployments.
type NodeReplicasStore interface {
	NodeByUUID(uuid string) (*store.Node, error)
	InstancesForNode(nodeID uint) ([]store.Instance, error)
	GetDeployment(id uint) (*store.Deployment, error)
	DeploymentRequirements(id uint) (nodelabel.Requirements, error)
	LatestScheduleEvent(deploymentID uint) (store.InstanceEvent, bool, error)
	LatestDrainFailure(deploymentID, sourceNodeID, sourceInstanceID uint) (*store.Instance, error)
}

// FailureMessage is a failed instance's structured reason as the client
// renders it, nil for one without. dep reads the instance's deployment when
// the reason needs it, nil when it cannot be read.
type FailureMessage func(failed *store.Instance, dep func() *store.Deployment) *dto.ProductMessage

// NodeReplicas is the use case of listing what still runs on a node and
// whether a drain moves it, so a drain can be followed to empty.
type NodeReplicas struct {
	store   NodeReplicasStore
	online  func(uuid string) bool
	failure FailureMessage
}

// NewNodeReplicas is the replicas of a node over the store: online reports a
// node's agent connected (nil counts every node), failure renders why a
// replacement failed.
func NewNodeReplicas(st NodeReplicasStore, online func(uuid string) bool, failure FailureMessage) *NodeReplicas {
	return &NodeReplicas{store: st, online: online, failure: failure}
}

// NodeOccupancy is what still runs on a node.
type NodeOccupancy struct {
	Scheduling store.NodeScheduling
	// DrainOffline says the node is being drained while its agent is not
	// connected, so nothing there can stop.
	DrainOffline bool
	// Replicas is empty, never nil, when nothing runs there.
	Replicas []dto.NodeReplica
}

// Of lists the instances on the node that are neither stopped nor failed. On
// a node being drained, one that waits to be replaced says what the scheduler
// and the last attempt answered. A deployment that cannot be read counts as
// deleted meanwhile, and its instances are left out.
//
// It is KindNotFound when the node cannot be read and KindInternal for any
// other failure.
func (n *NodeReplicas) Of(uuid string) (*NodeOccupancy, error) {
	node, err := n.store.NodeByUUID(uuid)
	if err != nil {
		return nil, notFound(err)
	}
	insts, err := n.store.InstancesForNode(node.ID)
	if err != nil {
		return nil, internal(err)
	}
	out := &NodeOccupancy{Scheduling: node.Scheduling, Replicas: []dto.NodeReplica{}}
	out.DrainOffline = node.Scheduling == store.NodeDraining && n.online != nil && !n.online(node.UUID)
	kinds := map[uint]string{}
	names := map[uint]string{}
	feedback := map[uint]dto.NodeReplica{}
	for _, inst := range insts {
		if inst.State == proto.InstStopped || inst.State == proto.InstFailed {
			continue
		}
		kind, seen := kinds[inst.DeploymentID]
		if !seen {
			dep, err := n.store.GetDeployment(inst.DeploymentID)
			if err != nil {
				continue // deleted meanwhile
			}
			if kind, err = n.drainKind(dep, node); err != nil {
				return nil, internal(err)
			}
			kinds[dep.ID], names[dep.ID] = kind, dep.Name
			if node.Scheduling == store.NodeDraining && kind != drainPinned {
				detail, err := n.DrainFeedback(dep.ID, node.ID, inst)
				if err != nil {
					return nil, internal(err)
				}
				feedback[dep.ID] = detail
			}
		}
		item := dto.NodeReplica{Instance: inst.UUID, DeploymentID: inst.DeploymentID, Deployment: names[inst.DeploymentID], State: inst.State, Kind: kind}
		if inst.State != proto.InstDraining && inst.State != proto.InstRemoving {
			detail := feedback[inst.DeploymentID]
			item.DrainReason, item.DrainReasonAt, item.DrainMessage = detail.DrainReason, detail.DrainReasonAt, detail.DrainMessage
		}
		out.Replicas = append(out.Replicas, item)
	}
	return out, nil
}

// drainKind says whether a drain moves a deployment's replica off node: a
// pool replica is replaced elsewhere unless its requirements name only this
// node; a multi-node or PD rank names its node.
func (n *NodeReplicas) drainKind(dep *store.Deployment, node *store.Node) (string, error) {
	pd, err := planning.PDOf(dep.Placement)
	if err != nil {
		return "", err
	}
	if pd != nil || dep.NNodes > 1 {
		return drainNamed, nil
	}
	reqs, err := n.store.DeploymentRequirements(dep.ID)
	if err != nil {
		return "", err
	}
	if pinned, ok := planning.PinnedNode(reqs); ok && pinned == node.UUID {
		return drainPinned, nil
	}
	return drainPool, nil
}

// DrainFeedback reads the deployment's existing scheduler observations and
// failed attempts, those newer than source, its instance on the node. Keep
// their time visible: a historical refusal is useful context, but does not
// prove that a fresh scheduling attempt will fail.
func (n *NodeReplicas) DrainFeedback(deploymentID, nodeID uint, source store.Instance) (dto.NodeReplica, error) {
	out := dto.NodeReplica{}
	event, found, err := n.store.LatestScheduleEvent(deploymentID)
	if err != nil {
		return out, err
	}
	if found && !event.CreatedAt.Before(source.CreatedAt) {
		var data struct {
			Scheduler *dto.ScheduleReason `json:"scheduler"`
		}
		if json.Unmarshal([]byte(event.Data), &data) == nil && data.Scheduler != nil {
			at := event.CreatedAt
			out.DrainReason, out.DrainReasonAt = data.Scheduler, &at
		}
	}
	failed, err := n.store.LatestDrainFailure(deploymentID, nodeID, source.ID)
	if err != nil || failed == nil {
		return out, err
	}
	out.DrainMessage, out.DrainFailure = failed.Message, n.failure(failed, n.lookup(deploymentID))
	return out, nil
}

// lookup reads deployment id when called, nil when it cannot be read: for a
// failure that names the deployment's template image, which only an engine
// refusing its arguments needs.
func (n *NodeReplicas) lookup(id uint) func() *store.Deployment {
	return func() *store.Deployment {
		dep, err := n.store.GetDeployment(id)
		if err != nil {
			return nil
		}
		return dep
	}
}
