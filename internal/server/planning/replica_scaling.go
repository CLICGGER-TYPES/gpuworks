package planning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Scaling grows and shrinks a deployment's replicas: the one path an
// operator's PUT /deployments/{id}/replicas and PUT /deployments/{id}/pd
// and the automation's scheduled replica counts take. A multi-node or PD
// deployment the platform places gets the nodes of its new replicas picked
// as at creation (ChooseReplicaNodes, ChoosePDUnits).
type Scaling struct {
	Store ScalingStore
	// Resolve resolves the networks of nodes (network.Service.Resolve).
	Resolve func([]store.Node) (netplan.Resolution, error)
	// Online says a node's agent is connected; nil reads the node's stored
	// state.
	Online func(nodeUUID string) bool
	// UCXNetlinkHang is the live UCX hang fact of a node (the hub's); nil
	// leaves no node out of a PD placement.
	UCXNetlinkHang UCXNetlinkHangOf
	// Scheduling says the nodes this scaling picks are a scheduling decision
	// of the leadership term (the scheduling automation's replica orders):
	// they are written only while the term's scheduling generation is
	// current (store.ScheduleDeploymentReplicaUnits, ADR 0109 decision 2),
	// so a term another member's has superseded does not move the units the
	// new leader placed. An operator's request leaves it false and is
	// written as the business write it is. A single-node deployment's count
	// is fenced the same way (store.ScheduleDeploymentReplicas).
	Scheduling bool
}

// writeReplicaUnits writes a multi-node deployment's replicas, fenced by
// the term's scheduling generation when the scaling is a scheduling one.
func (s Scaling) writeReplicaUnits(id uint, patch store.ReplicaUnitsPatch) error {
	if s.Scheduling {
		return tenantScaleErr(s.Store.ScheduleDeploymentReplicaUnits(context.Background(), id, patch))
	}
	return tenantScaleErr(s.Store.SetDeploymentReplicaUnits(id, patch))
}

// tenantScaleErr is err, with the store's refusal of more replicas for a
// disabled tenant (ADR 0100 decision 5) as the conflict it is to the caller.
func tenantScaleErr(err error) error {
	if errors.Is(err, store.ErrTenantDisabled) {
		return scaleErr(ScaleConflict, messages.TenantDisabled())
	}
	return err
}

// refusePDGrowth refuses a PD update that names a unit dep's placement does
// not have while its tenant is disabled (ADR 0100 decision 5): a new unit is
// new work, and a moved one drains its running replica while the new one
// would wait. Fewer of the same units never are. The tenant's state comes
// from the store's snapshot; the controller holds any unit placed for a
// disabled tenant whatever this answered.
func (s Scaling) refusePDGrowth(dep *store.Deployment, current, next *PDPlacement) error {
	if !pdUnitsAdded(current, next) {
		return nil
	}
	return tenantScaleErr(s.Store.TenantRefusal(dep.TenantID))
}

// pdUnitsAdded reports whether next names a unit, with its role and its
// whole shape, that current does not.
func pdUnitsAdded(current, next *PDPlacement) bool {
	held := map[string]int{}
	key := func(role string, unit PDUnit) string {
		return role + "|" + unit.ShapeKey()
	}
	if current != nil {
		for role, r := range current.Roles {
			for _, unit := range r.Units {
				held[key(role, unit)]++
			}
		}
	}
	if next == nil {
		return false
	}
	for role, r := range next.Roles {
		for _, unit := range r.Units {
			k := key(role, unit)
			if held[k] == 0 {
				return true
			}
			held[k]--
		}
	}
	return false
}

// writePlacement writes a PD deployment's placement, fenced as
// writeReplicaUnits is. Either write happens only while the stored placement
// is still from, the one it was judged against (store.ErrStateChanged
// otherwise, ADR 0131 decision 3); the scheduling controller's is fenced by
// its scheduling generation as well.
func (s Scaling) writePlacement(id uint, from, placement, nodeIDs string, nodeID uint) error {
	if s.Scheduling {
		return s.Store.ScheduleDeploymentPlacement(context.Background(), id, from, placement, nodeIDs, nodeID)
	}
	return s.Store.SetDeploymentPlacement(id, from, placement, nodeIDs, nodeID)
}

// ScaleErrorKind is what a scaling failure is, for the caller's response:
// the request is invalid, the cluster cannot take it now, or the deployment
// is gone. A failure of no kind is the server's own.
type ScaleErrorKind int

const (
	ScaleInvalid ScaleErrorKind = iota + 1
	ScaleConflict
	ScaleGone
)

// ScaleError is a scaling failure of a kind; Err is the product error (or the
// store's not found) it carries.
type ScaleError struct {
	Kind ScaleErrorKind
	Err  error
}

func (e *ScaleError) Error() string { return e.Err.Error() }
func (e *ScaleError) Unwrap() error { return e.Err }

func scaleErr(kind ScaleErrorKind, err error) error { return &ScaleError{Kind: kind, Err: err} }

// ScaleErrorKindOf is the kind of a scaling failure and the error it
// carries; 0 for a failure of the server's own.
func ScaleErrorKindOf(err error) (ScaleErrorKind, error) {
	var scale *ScaleError
	if errors.As(err, &scale) {
		return scale.Kind, scale.Err
	}
	return 0, err
}

// UnitPlacementNone says no group of nodes can take the request, with how
// many nodes each check left out.
func UnitPlacementNone(counts UnitSuggestCounts) error {
	params := map[string]any{
		"nodes": counts.Nodes, "unmet": counts.Unmet, "cordoned": counts.Cordoned, "offline": counts.Offline,
		"busy": counts.Busy, "no_network": counts.NoNetwork, "no_peer_memory": counts.NoPeerMemory, "largest": counts.Largest,
	}
	if counts.UCXNetlink > 0 {
		// Nodes left out because their kernel hangs UCX, and the first few
		// by name, so the operator knows which to fix (pdmode.UCXNetlinkFixes).
		params["ucx_netlink_hang"] = counts.UCXNetlink
		params["ucx_netlink_nodes"] = counts.UCXNetlinkNodes
	}
	if counts.ImageDriverTooOld > 0 {
		// Nodes whose NVIDIA driver is below the image's floor, the first
		// few by name, and the floor they miss.
		params["image_driver_too_old"] = counts.ImageDriverTooOld
		params["image_driver_too_old_nodes"] = counts.ImageDriverTooOldNodes
		params["minimum_driver"] = counts.MinimumDriver
	}
	return messages.NewProductError(messages.ErrorUnitPlacementNone, "no group of nodes can take the deployment now", params)
}

// PDPlacementNone is UnitPlacementNone for a PD mode over RDMA when the
// peer-memory module kept nodes out: the operator learns which module to load
// and how, rather than only that nothing fits.
func PDPlacementNone(mode pdmode.Mode, vendor string, counts UnitSuggestCounts) error {
	if !mode.PeerMemory || counts.NoPeerMemory == 0 {
		return UnitPlacementNone(counts)
	}
	module, fix := accelerator.PeerMemoryModule(vendor), accelerator.PeerMemoryFix(vendor)
	return messages.NewProductError(messages.ErrorPDPeerMemoryNone,
		fmt.Sprintf("no node can take the deployment: %d of %d nodes cannot register their cards' memory with the RDMA NIC (%s not loaded); run on them: %s", counts.NoPeerMemory, counts.Nodes, module, fix),
		map[string]any{"mode": mode.Name, "nodes": counts.Nodes, "no_peer_memory": counts.NoPeerMemory, "module": module, "fix": fix})
}

// ScaleScheduled sets a deployment's replica count for a caller inside the
// server (the scheduling automation) the way the API does for an operator:
// a single-node deployment records the desired count, a multi-node
// deployment placed automatically gets the units AutoReplicaUnits picks (new
// replicas on nodes chosen as at creation, a shrink dropping the newest),
// and a PD deployment's role gets its count through the PD update
// (ApplyPDUpdate), which also holds a role to its mode's minimum. A refusal
// is a product error with its code: a deployment placed by hand, no
// placement for a new replica, a role below its minimum. The count of a
// non-PD deployment is clamped to ReplicaBounds; a PD role's is refused
// outside them.
//
// A deployment another write changed between the read here and the write is
// store.ErrStateChanged, with nothing written. It is not tried again here:
// the caller judges the order again first, since a count that was a shrink
// may have become a growth (ADR 0131 decision 4).
func (s Scaling) ScaleScheduled(deploymentID uint, role string, replicas int) error {
	dep, err := s.Store.GetDeployment(deploymentID)
	if err != nil {
		return err
	}
	if err := ScheduledReplicasRefusal(dep, role); err != nil {
		return err
	}
	if pd, _ := PDOf(dep.Placement); pd != nil {
		return s.scalePDRole(dep, pd, role, replicas)
	}
	lowest, highest := ReplicaBounds(dep, role)
	replicas = min(max(replicas, lowest), highest)
	if max(dep.Replicas, 1) == replicas {
		return nil
	}
	if dep.NNodes > 1 {
		units, err := s.AutoReplicaUnits(dep, replicas, nil, nil)
		if err != nil {
			return err
		}
		return s.ApplyReplicaUnits(dep, units)
	}
	if s.Scheduling {
		return tenantScaleErr(s.Store.ScheduleDeploymentReplicas(context.Background(), dep.ID, dep.Replicas, replicas))
	}
	return tenantScaleErr(s.Store.ScaleDeploymentReplicas(dep.ID, dep.Replicas, replicas, nil))
}

// scalePDRole gives one role of a PD deployment placed by the platform a
// count of units: a shrink drops the newest, a grow adds units with no node,
// which the PD update places beside the ones that are.
func (s Scaling) scalePDRole(dep *store.Deployment, pd *PDPlacement, role string, replicas int) error {
	lowest, highest := ReplicaBounds(dep, role)
	if replicas < lowest || replicas > highest {
		return ReplicasOutOfBounds(role, replicas, lowest, highest)
	}
	units := slices.Clone(pd.Units(role))
	if len(units) == replicas {
		return nil
	}
	if len(units) > replicas {
		units = units[:replicas]
	}
	for len(units) < replicas {
		units = append(units, PDUnit{})
	}
	shape := pd.Roles[role]
	shape.Units = units
	_, err := s.ApplyPDUpdate(dep, pd, PDUpdate{Roles: map[string]PDRole{role: shape}})
	return err
}

// ApplyPDUpdate applies a PD update to a running deployment and stores the
// placement it moves to: the nodes of new units are filled in for a
// deployment the platform places (AutoPDRoles), the result is checked
// against the mode and the nodes, and the placement is written. update.Roles
// gets the nodes filled in.
func (s Scaling) ApplyPDUpdate(dep *store.Deployment, current *PDPlacement, update PDUpdate) (*PDPlacement, error) {
	if dep.UnitsAuto && len(update.Roles) > 0 {
		if err := s.AutoPDRoles(dep, current, update.Roles); err != nil {
			return nil, err
		}
	}
	applied, err := ApplyPDUpdate(current, dep.Engine, update)
	if err != nil {
		return nil, scaleErr(ScaleInvalid, err)
	}
	next := applied.Placement
	if err := s.refusePDGrowth(dep, current, next); err != nil {
		return nil, err
	}
	nodes := map[string]*store.Node{}
	var nodeIDs []uint
	for _, uuid := range next.NodeUUIDs(applied.Mode) {
		node, err := s.Store.NodeWithGPUs(uuid)
		if errors.Is(err, store.ErrNotFound) {
			continue // ValidatePDNodes names the missing node
		}
		if err != nil {
			return nil, err
		}
		nodes[uuid] = node
		nodeIDs = append(nodeIDs, node.ID)
	}
	if _, err := ValidatePDNodes(next, applied.Mode, nodes, false); err != nil {
		return nil, scaleErr(ScaleInvalid, err)
	}
	encoded, err := WithPD(dep.Placement, next)
	if err != nil {
		return nil, err
	}
	primary := dep.NodeID
	if len(nodeIDs) > 0 {
		primary = nodeIDs[0]
	}
	nodeIDsJSON, _ := json.Marshal(nodeIDs)
	if err := s.writePlacement(dep.ID, dep.Placement, encoded, string(nodeIDsJSON), primary); err != nil {
		return nil, err
	}
	return next, nil
}

// AutoPDRoles fills the nodes of the new units a PD update leaves out, for a
// deployment the platform places: beside the units that are placed, in the
// group they are in. A named node is the new unit's first placement and is
// checked with the rest by ValidatePDNodes.
func (s Scaling) AutoPDRoles(dep *store.Deployment, current *PDPlacement, roles map[string]PDRole) error {
	mode, ok := pdmode.Lookup(current.Mode)
	if !ok {
		return nil
	}
	fixed := map[string][]PDUnit{}
	var needs []PDRoleNeed
	open := false
	for _, role := range mode.Roles {
		r, stated := roles[role]
		if !stated {
			fixed[role] = append(fixed[role], current.Units(role)...)
			continue
		}
		need := PDRoleNeed{Role: role}
		for _, unit := range r.Units {
			if unit.NodeUUID != "" {
				fixed[role] = append(fixed[role], unit)
				continue
			}
			if len(unit.Followers) > 0 {
				return scaleErr(ScaleInvalid, messages.NewProductError(messages.ErrorAutoPlacementPDMultiNode, fmt.Sprintf("automatic placement takes PD units that fit one node; the %s role's units span nodes - name their nodes", role), map[string]any{"role": role}))
			}
			need.Units++
			need.GPUs = current.RankGPUs(role, unit)
			open = true
		}
		if need.Units > 0 {
			needs = append(needs, need)
		}
	}
	if !open {
		return nil
	}
	reqs, err := s.Store.DeploymentRequirements(dep.ID)
	if err != nil {
		return err
	}
	facts, err := LoadUnitSuggestFacts(s.Store, s.Resolve, dep, reqs, ListedPDRanks(current, fixed), s.Online, s.UCXNetlinkHang, 1, 1)
	if err != nil {
		return err
	}
	chosen, counts, ok := ChoosePDUnits(facts, needs, fixed, dep.PlacementStrategy, func(map[string][]PDUnit) string { return "" })
	if !ok {
		return scaleErr(ScaleConflict, UnitPlacementNone(counts))
	}
	for role := range roles {
		r := roles[role]
		r.Units = chosen[role]
		roles[role] = r
	}
	return nil
}

// ListedPDRanks are the cards the units will take on their nodes, as ranks
// the choice must leave alone: the units that stay where they are claim their
// cards before the others are placed beside them.
func ListedPDRanks(pd *PDPlacement, units map[string][]PDUnit) []ListedRank {
	var out []ListedRank
	for role, list := range units {
		for _, unit := range list {
			gpus := pd.RankGPUs(role, unit)
			for _, rank := range unit.Ranks() {
				out = append(out, ListedRank{NodeUUID: rank.NodeUUID, GPUs: gpus})
			}
		}
	}
	return out
}
