package deployment

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ReplicaReader reads a deployment, its instances and its node requirements
// in the caller's tenant; *store.TenantStore is one.
type ReplicaReader interface {
	Deployment(id uint) (*store.Deployment, error)
	InstancesForDeployment(depID uint) ([]store.Instance, error)
	DeploymentRequirements(id uint) (nodelabel.Requirements, error)
}

// ReplicaEvents records a changed replica count on a deployment's timeline;
// *store.Store is one.
type ReplicaEvents interface {
	AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any)
}

// ReplicaStore reads the nodes a new replica is named for and the model it
// runs, writes the count and records it; *store.Store is one. It does not
// check the tenant: a deployment reaches it only after the ReplicaReader
// found it.
type ReplicaStore interface {
	planning.NodeFactsReader
	ReplicaEvents
	NodeWithGPUs(uuid string) (*store.Node, error)
	GetModel(id uint) (*store.Model, error)
	ScaleDeploymentReplicas(id uint, from, replicas int, drain []string) error
}

// ReplicaScaling picks and writes the replicas of a multi-node deployment;
// planning.Scaling is one.
type ReplicaScaling interface {
	AutoReplicaUnits(dep *store.Deployment, replicas int, placeOn, remove []string) ([]planning.PDUnit, error)
	ApplyReplicaUnits(dep *store.Deployment, units []planning.PDUnit) error
}

// ReplicaChecks are what new replicas are judged by before the count is
// written: whether a named node has room for one, whether the cards the
// deployment is pinned to hold them all, and its tenant's count limits. A
// refusal of the last two carries its own Kind; *Service is one.
type ReplicaChecks interface {
	TrialReplica(ctx context.Context, dep *store.Deployment, reqs nodelabel.Requirements, node *store.Node, model *store.Model) (*scheduler.Reason, error)
	CheckPinnedReplicaGrowth(dep *store.Deployment, from, to int) error
	CheckReplicaCounts(dep *store.Deployment, from, to int) error
}

// PlacementHints takes the nodes a deployment's new replicas start on first;
// *lifecycle.Orders is one.
type PlacementHints interface {
	HintPlacement(deploymentID uint, nodes []string)
}

// ReplicaDeps is what changing a deployment's replicas reads, asks and
// writes through.
type ReplicaDeps struct {
	Read    ReplicaReader
	Store   ReplicaStore
	Scaling ReplicaScaling
	Checks  ReplicaChecks
	Hints   PlacementHints
	Match   UnitMatcher
	// Online reports whether a node's agent is connected; nil reads the
	// node's stored state.
	Online func(uuid string) bool
	// Resolve resolves the networks of nodes (network.Service.Resolve).
	Resolve func([]store.Node) (netplan.Resolution, error)
}

// ReplicaChanges is the use case of changing how many replicas a deployment
// that is not PD runs. PD deployments scale their roles (PDChanges).
type ReplicaChanges struct{ d ReplicaDeps }

// NewReplicaChanges is the replica change use case over d.
func NewReplicaChanges(d ReplicaDeps) *ReplicaChanges { return &ReplicaChanges{d: d} }

// ReplicasWanted is what a deployment's replicas are asked to become. A
// single-node deployment, or a multi-node one the platform places, states
// Replicas; when it shrinks it may name in Remove the instances whose
// replicas go, and when it grows the nodes in PlaceOn its new replicas start
// on first. Any other multi-node deployment lists every replica in Units.
type ReplicasWanted struct {
	Replicas *int
	Remove   []string
	Units    []planning.PDUnit
	PlaceOn  []string
}

// ReplicaChange is the change of one deployment that was found.
type ReplicaChange struct {
	c   *ReplicaChanges
	dep *store.Deployment
}

// Of finds the deployment to scale, so a caller can answer that it does not
// exist before it reads what is wanted. Any failure to read it is
// KindNotFound.
func (c *ReplicaChanges) Of(deploymentID uint) (*ReplicaChange, error) {
	dep, err := c.d.Read.Deployment(deploymentID)
	if err != nil {
		return nil, notFound(err)
	}
	return &ReplicaChange{c: c, dep: dep}, nil
}

// Apply writes the replicas wanted, records a changed count on the
// deployment's timeline as actor's order (nobody's when empty), and returns
// the deployment as it is afterwards.
//
// limit, when not nil, is the refusal of a limit on the whole server under
// which only fewer replicas are served (ADR 0091): any other change is
// refused with it, as KindForbidden. The count is compared with the one Of
// read, and the write happens only while the stored count is still that one,
// so no concurrent write turns a shrink into a growth.
//
// A refused change writes, hints and records nothing.
func (r *ReplicaChange) Apply(ctx context.Context, want ReplicasWanted, limit *messages.ProductError, actor string) (*store.Deployment, error) {
	dep := r.dep
	pd, err := planning.PDOf(dep.Placement)
	if err != nil {
		return nil, internal(err)
	}
	if pd != nil {
		return nil, replicasShape("a PD deployment scales its roles with PUT /deployments/{id}/pd", "pd")
	}
	if dep.State == store.DeployDeleting {
		return nil, beingDeleted()
	}
	if limit != nil && !want.shrinks(dep) {
		return nil, forbidden(limit)
	}
	if dep.NNodes > 1 {
		return r.applyMultiNode(want, actor)
	}
	return r.applyCount(ctx, want, actor)
}

// shrinks reports whether want asks a single-node deployment for fewer
// replicas than it wants now. A multi-node deployment's replicas are written
// as a list of units, which may also move them, so a request never counts as
// a shrink here.
func (want ReplicasWanted) shrinks(dep *store.Deployment) bool {
	return dep.NNodes <= 1 && want.Replicas != nil && len(want.Units) == 0 && len(want.PlaceOn) == 0 &&
		*want.Replicas >= 1 && *want.Replicas < max(dep.Replicas, 1)
}

// applyMultiNode changes the replicas of a multi-node deployment: the listed
// ones, or for a deployment the platform places as many as wanted, with
// nodes optionally named for the new replicas' first placement.
func (r *ReplicaChange) applyMultiNode(want ReplicasWanted, actor string) (*store.Deployment, error) {
	if r.dep.UnitsAuto && len(want.Units) == 0 && want.Replicas != nil {
		units, err := r.c.d.Scaling.AutoReplicaUnits(r.dep, *want.Replicas, want.PlaceOn, want.Remove)
		if err != nil {
			return nil, scalingRefused(err)
		}
		return r.writeUnits(units, actor)
	}
	if want.Replicas != nil || len(want.Remove) > 0 || len(want.Units) == 0 {
		return nil, replicasShape("a multi-node deployment's replicas are listed as units", "units")
	}
	return r.writeUnits(want.Units, actor)
}

// writeUnits writes a multi-node deployment's listed replicas. The count it
// records is the one read after the write.
func (r *ReplicaChange) writeUnits(units []planning.PDUnit, actor string) (*store.Deployment, error) {
	current := max(r.dep.Replicas, 1)
	if err := r.c.d.Checks.CheckReplicaCounts(r.dep, current, len(units)); err != nil {
		return nil, err
	}
	if err := r.c.d.Scaling.ApplyReplicaUnits(r.dep, units); err != nil {
		if errors.Is(err, store.ErrStateChanged) {
			return nil, replicasChangedMeanwhile()
		}
		return nil, scalingRefused(err)
	}
	updated, err := r.c.d.Read.Deployment(r.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	r.record(current, max(updated.Replicas, 1), actor)
	return updated, nil
}

// applyCount changes the replica count of a single-node deployment. This is
// desired state, a stopped deployment's included. Capacity is checked by the
// controller for each launch: pinned cards remain pinned, and a replica
// waiting for them is explained by the placement status and the events.
func (r *ReplicaChange) applyCount(ctx context.Context, want ReplicasWanted, actor string) (*store.Deployment, error) {
	replicas, err := wantedCount(want)
	if err != nil {
		return nil, err
	}
	current := max(r.dep.Replicas, 1)
	if err := r.checkRemove(want.Remove, max(current-replicas, 0)); err != nil {
		return nil, err
	}
	if len(want.PlaceOn) > 0 {
		if grow := max(replicas-current, 0); len(want.PlaceOn) > grow {
			return nil, invalid(productError(messages.ErrorReplicasPlaceOnTooMany, "more nodes named than replicas added", map[string]any{"count": len(want.PlaceOn), "maximum": grow}))
		}
		if err := r.checkPlaceOn(ctx, want.PlaceOn); err != nil {
			return nil, err
		}
	}
	// Replicas past what the operator's pinned cards hold at once would never
	// start: growing past them is refused here, with the figures.
	if err := r.c.d.Checks.CheckPinnedReplicaGrowth(r.dep, current, replicas); err != nil {
		return nil, err
	}
	// More replicas than the tenant's count limits leave room for are
	// refused here (ADR 0102 decision 3.1); fewer never are.
	if err := r.c.d.Checks.CheckReplicaCounts(r.dep, current, replicas); err != nil {
		return nil, err
	}
	if err := r.c.d.Store.ScaleDeploymentReplicas(r.dep.ID, r.dep.Replicas, replicas, want.Remove); err != nil {
		return nil, countUnwritten(err)
	}
	if len(want.PlaceOn) > 0 {
		r.c.d.Hints.HintPlacement(r.dep.ID, want.PlaceOn)
	}
	r.record(current, replicas, actor)
	updated, err := r.c.d.Read.Deployment(r.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	return updated, nil
}

// wantedCount is the count want states for a single-node deployment, refused
// outside 1 to planning.MaxReplicas or when it lists units instead.
func wantedCount(want ReplicasWanted) (int, error) {
	if len(want.Units) > 0 {
		return 0, replicasShape("a single-node deployment's replicas are a count", "replicas")
	}
	if want.Replicas == nil || *want.Replicas < 1 {
		return 0, invalid(productError(messages.ErrorReplicasTooFew, "replicas must be at least 1; stop the deployment to run none", map[string]any{"minimum": 1}))
	}
	if *want.Replicas > planning.MaxReplicas {
		return 0, invalid(productError(messages.ErrorReplicasTooMany, fmt.Sprintf("replicas must be at most %d", planning.MaxReplicas), map[string]any{"maximum": planning.MaxReplicas}))
	}
	return *want.Replicas, nil
}

// checkRemove checks the instances named for the replicas a shrink drops: no
// more than it drops, and each the leader of another replica.
func (r *ReplicaChange) checkRemove(remove []string, dropped int) error {
	if len(remove) > dropped {
		return invalid(productError(messages.ErrorReplicasRemoveTooMany, "more instances named than replicas removed", map[string]any{"count": len(remove), "maximum": dropped}))
	}
	if len(remove) == 0 {
		return nil
	}
	insts, err := r.c.d.Read.InstancesForDeployment(r.dep.ID)
	if err != nil {
		return internal(err)
	}
	match, err := r.c.d.Match(r.dep, insts)
	if err != nil {
		return internal(err)
	}
	for i, uuid := range remove {
		slot := match.SlotOf(uuid)
		if slot == nil || slot.Inst.UUID != uuid || slices.Contains(remove[:i], uuid) {
			return invalid(productError(messages.ErrorReplicasRemoveInvalid, "a named instance does not fill a replica of this deployment", map[string]any{"instance": uuid}))
		}
	}
	return nil
}

// countUnwritten is a replica count the store did not write: the tenant is
// disabled, the count changed or the deployment was deleted since it was
// read, or the write failed.
func countUnwritten(err error) error {
	switch {
	case errors.Is(err, store.ErrTenantDisabled):
		return conflict(messages.TenantDisabled())
	case errors.Is(err, store.ErrStateChanged):
		return replicasChangedMeanwhile()
	}
	return missingOrInternal(err)
}

// record puts a change of the replica count on the deployment's timeline; an
// order that changes nothing leaves no entry.
func (r *ReplicaChange) record(from, to int, actor string) {
	if from != to {
		recordReplicasChanged(r.c.d.Store, r.dep, map[string]any{"from": from, "to": to}, actor)
	}
}

// recordReplicasChanged writes a changed replica count on dep's timeline, in
// dep's tenant (ADR 0099 decision 2), as actor's order. It is a lifecycle
// entry, as the scheduling history lists it: a deployment's placement status
// reads the newest schedule entry, which this is not.
func recordReplicasChanged(events ReplicaEvents, dep *store.Deployment, params map[string]any, actor string) {
	if actor != "" {
		params["actor"] = actor
	}
	events.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindLifecycle, store.EventReplicasChanged, params)
}

// replicasShape refuses a request whose shape is not the deployment's; want
// names the one it takes.
func replicasShape(text, want string) error {
	return invalid(productError(messages.ErrorReplicasBodyShape, text, map[string]any{"want": want}))
}

// replicasChangedMeanwhile refuses a write judged against replicas another
// write has changed since they were read.
func replicasChangedMeanwhile() error {
	return conflict(productError(messages.ErrorReplicasChanged, "the replicas changed since the request was read; read them again", nil))
}

// scalingRefused is a failure of planning.Scaling with the Kind its own kind
// of failure (planning.ScaleErrorKindOf) is here.
func scalingRefused(err error) error {
	kind, inner := planning.ScaleErrorKindOf(err)
	switch kind {
	case planning.ScaleInvalid:
		return invalid(inner)
	case planning.ScaleConflict:
		return conflict(inner)
	case planning.ScaleGone:
		return notFound(inner)
	}
	return internal(inner)
}
