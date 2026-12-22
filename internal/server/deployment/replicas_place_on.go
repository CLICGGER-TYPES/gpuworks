package deployment

import (
	"context"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// checkPlaceOn checks the nodes a growing single-node deployment names for
// its new replicas: each is known, online, takes replicas, satisfies the
// deployment's node requirements, and has room for a replica now
// (ReplicaChecks.TrialReplica). A node named twice is tried once: the
// controller's pool counts the second replica on it.
func (r *ReplicaChange) checkPlaceOn(ctx context.Context, uuids []string) error {
	d := r.c.d
	reqs, err := d.Read.DeploymentRequirements(r.dep.ID)
	if err != nil {
		return internal(err)
	}
	var model *store.Model
	seen := map[string]bool{}
	for _, uuid := range uuids {
		node, err := d.Store.NodeWithGPUs(uuid)
		if errors.Is(err, store.ErrNotFound) {
			return placeOnRefused(uuid, "unknown", nil)
		}
		if err != nil {
			return internal(err)
		}
		if err := r.checkNamedNode(node, reqs); err != nil {
			return err
		}
		if seen[uuid] {
			continue
		}
		seen[uuid] = true
		if model == nil {
			if model, err = d.Store.GetModel(r.dep.ModelID); err != nil {
				return internal(err)
			}
		}
		refusal, err := d.Checks.TrialReplica(ctx, r.dep, reqs, node, model)
		if err != nil {
			return internal(err)
		}
		if refusal != nil {
			return placeOnRefused(node.DisplayName(), "no_room", map[string]any{"code": refusal.Code, "params": refusal.Params})
		}
	}
	return nil
}

// checkNamedNode refuses a node that may not take a new replica whatever
// room it has.
func (r *ReplicaChange) checkNamedNode(node *store.Node, reqs nodelabel.Requirements) error {
	d := r.c.d
	row := []store.Node{*node}
	online := d.Online
	if online == nil {
		online = planning.StoredOnline(row)
	}
	switch {
	case !online(node.UUID):
		return placeOnRefused(node.DisplayName(), "offline", nil)
	case !node.Scheduling.TakesReplicas():
		return placeOnRefused(node.DisplayName(), "cordoned", nil)
	}
	if err := planning.MatchRequirements(node, planning.LoadNodeFacts(d.Store, d.Resolve, row, reqs), reqs); err != nil {
		return placeOnRefused(node.DisplayName(), "requirements", map[string]any{"detail": err.Error()})
	}
	return nil
}

// placeOnRefused refuses a node named for a new replica, for reason and with
// the params that explain it.
func placeOnRefused(node, reason string, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	params["node"], params["reason"] = node, reason
	return conflict(productError(messages.ErrorReplicasPlaceOnRefused, fmt.Sprintf("node %s cannot take a new replica: %s", node, reason), params))
}

// TrialReplica plans one more replica of dep on node as the candidate pool
// does and answers why it cannot be placed there now, nil when it can. The
// plan is a preview: no port is reserved and no card assigned.
func (s *Service) TrialReplica(ctx context.Context, dep *store.Deployment, reqs nodelabel.Requirements, node *store.Node, model *store.Model) (*scheduler.Reason, error) {
	launch, layer, _, err := planning.DeploymentLaunch(dep, reqs, node, model, nil)
	if err != nil {
		return nil, err
	}
	launch.Preview = true
	_, refusal, err := planning.PlanTemplateLaunch(ctx, s.d.Store, s.networks(), node, launch, layer)
	return refusal, err
}
