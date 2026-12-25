package controller

import (
	"errors"
	"sort"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// drainMessage is what an instance moved off a draining node says.
const drainMessage = "its node is draining; replaced on another node"

// nodeDrain moves a pool-placed deployment's replicas off draining nodes
// without lowering how many serve: a replica there keeps serving while a
// replacement starts on another node (one surge unit), and is released into
// the ordinary draining path only once enough replacements run. One replica
// is moved at a time per deployment.
//
// It returns the units to reconcile - the deployment's own, plus a surge unit
// while a replacement is needed - and insts with any released instance marked
// draining. Multi-node and PD replicas name their nodes: drainNamedUnits
// moves them (node_failover_drain.go).
func (c *Controller) nodeDrain(deployment *unitDeployment, units []planning.Unit, insts []store.Instance) ([]planning.Unit, []store.Instance, error) {
	dep := deployment.dep
	if len(units) == 0 || !units[0].Pool() {
		return units, insts, nil
	}
	draining, err := c.store.DrainingNodeIDs()
	if err != nil || len(draining) == 0 {
		return units, insts, err
	}
	var movable []int
	serving, active := 0, 0
	for i, inst := range insts {
		if inst.Headless || !planning.InstanceActive(inst.State) {
			continue
		}
		active++
		if draining[inst.NodeID] {
			movable = append(movable, i)
			continue
		}
		if inst.State == proto.InstRunning {
			serving++
		}
	}
	if len(movable) == 0 {
		return units, insts, nil
	}
	replicas := max(dep.Replicas, 1)
	sort.SliceStable(movable, func(a, b int) bool { return insts[movable[a]].CreatedAt.Before(insts[movable[b]].CreatedAt) })
	release := &insts[movable[0]]
	// Releasing one leaves serving + len(movable) - 1 replicas taking
	// requests: never fewer than the deployment asks for. The surge
	// replaces the oldest replica on a draining node, which it is released
	// in favour of once it runs.
	//
	// For a tenant a count limit binds, the surge is judged on what it
	// holds beyond that replica (ADR 0102, 实施状态 item 7), and the
	// credit is tied to the replica: the replacement's rows name it
	// (Instance.ReplacesInstance), and while a replacement that names it
	// starts or runs no other launch is credited for it. Pool units are
	// interchangeable, so the credit is also given only while every unit
	// is filled and each replica either serves or waits on a draining
	// node. Once the replacement runs and the deployment is still short
	// (its replicas raised, or another replica lost), the replica is
	// released only when the count limits are what keeps the shortfall
	// from being filled (blockedByCounts): the release frees what the
	// launch that fills it needs, judged in full; otherwise the shortfall
	// is filled first, as for any tenant.
	limited := c.countsBind(dep)
	replacement := replacementNone
	if limited {
		replacement = replacementOf(release.UUID, insts)
	}
	short := serving+len(movable)-1 < replicas
	if short && !(replacement == replacementRunning && c.blockedByCounts(dep, *release)) {
		surge := planning.Unit{Index: len(units), Ranks: []planning.UnitRank{{}}}
		if limited && replacement == replacementNone && active == len(units) && serving+len(movable) == active {
			deployment.replace(unitRefOf(surge), *release)
		}
		surged := append(append([]planning.Unit(nil), units...), surge)
		return surged, insts, nil
	}
	err = c.store.TransitionInstances(dep.ID, []string{release.UUID}, store.ReplicaFillingStates(), proto.InstDraining, drainMessage)
	if errors.Is(err, store.ErrStateChanged) {
		return units, insts, nil
	}
	if err != nil {
		return units, insts, err
	}
	out := append([]store.Instance(nil), insts...)
	out[movable[0]].State = proto.InstDraining
	c.log.Info("replica moved off a draining node", "dep", dep.ID, "instance", release.UUID, "node", release.NodeID)
	return units, out, nil
}

// replacementState is how far the replacement started for a replica on a
// draining node got.
type replacementState int

const (
	// replacementNone: none was written, or it failed or is gone; the
	// replica's next replacement may be credited.
	replacementNone replacementState = iota
	// replacementStarting: it is active and not running yet.
	replacementStarting
	// replacementRunning: it runs.
	replacementRunning
)

// replacementOf is how far the replacement of replaced got, by the
// instances that name it (Instance.ReplacesInstance, written with their
// rows): a fact of the rows, so a new term or a restart reads it too.
func replacementOf(replaced string, insts []store.Instance) replacementState {
	state := replacementNone
	for _, inst := range insts {
		if inst.ReplacesInstance != replaced || !planning.InstanceActive(inst.State) {
			continue
		}
		if inst.State == proto.InstRunning {
			return replacementRunning
		}
		state = replacementStarting
	}
	return state
}
