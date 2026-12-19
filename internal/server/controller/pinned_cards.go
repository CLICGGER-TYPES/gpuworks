package controller

import (
	"slices"
	"sort"
	"strconv"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// pinnedCards is a launch an operator pinned to cards that a node refused:
// the node, the cards, and the node's own refusal.
type pinnedCards struct {
	node    *store.Node
	gpus    []int
	refusal scheduler.Reason
}

// mayBeHeld reports, without reading anything, whether the refusal can be
// the pinned cards being held by other deployments: a refusal for want of
// free cards, with every pinned card healthy and not held outside the
// platform. A card held outside the platform or not healthy is what the
// scheduler's own reason already says.
func (p pinnedCards) mayBeHeld() bool {
	if len(p.gpus) == 0 || p.node == nil {
		return false
	}
	switch p.refusal.Code {
	case scheduler.ReasonInsufficientEmptyGPUs, scheduler.ReasonInsufficientSharedGPUs, scheduler.ReasonNoFreeGPU,
		scheduler.ReasonGPUsHeldOutsidePlatform, scheduler.ReasonNoHealthyGPU:
	default:
		return false
	}
	for _, gpu := range p.node.OwnedGPUs() {
		if slices.Contains(p.gpus, gpu.Index) && (gpu.HeldOutsidePlatform() || !p.node.CardTakesWork(gpu)) {
			return false
		}
	}
	return true
}

// recordPinnedRefusal records reason, which refused a launch pinned to
// cards. When the pinned cards may be held by other deployments the record
// names them instead (pinnedGPUsRefusal), in place of the scheduler's count
// of free cards, which says nothing about the pin. Who holds them is read
// only when the record is written: a waiting deployment is refused on every
// pass, and recordRefusal writes the same refusal once per window.
func (c *Controller) recordPinnedRefusal(dep *store.Deployment, reason scheduler.Reason, at *rankPlace, pin pinnedCards) {
	if !pin.mayBeHeld() {
		c.recordRefusal(dep, reason, nil, at)
		return
	}
	c.recordRefusalAs(dep, reason, nil, at, &refusalRewrite{
		code: scheduler.ReasonPinnedGPUsUnavailable,
		rewrite: func(reason scheduler.Reason) scheduler.Reason {
			if named := c.pinnedGPUsRefusal(dep, pin); named != nil {
				return *named
			}
			return reason
		},
	})
}

// pinnedGPUsRefusal names the deployments that hold the cards pin names, each
// with the state of its instance there - for a deployment that is starting,
// running, asleep or on its way out the operator waits differently. Nil when
// no other deployment holds them: free cards that still do not fit (memory,
// sharing) keep the scheduler's reason, which says how. Cards are shared by
// every tenant, but only the pinned deployment's tenant's holders are named;
// another tenant's are counted in other_tenants, by deployment, sent only
// when there are any (ADR 0099 decision 7). The holder's tenant is on its
// instance row, so no read is added.
func (c *Controller) pinnedGPUsRefusal(dep *store.Deployment, pin pinnedCards) *scheduler.Reason {
	insts, err := c.store.InstancesForNode(pin.node.ID)
	if err != nil {
		return nil
	}
	sort.Slice(insts, func(i, j int) bool { return insts[i].ID < insts[j].ID })
	// The state each holding deployment is in on the pinned cards: its first
	// instance there.
	states := map[uint]string{}
	var ids, elsewhere []uint
	for _, inst := range insts {
		if inst.DeploymentID == dep.ID || !holdsCards(inst) {
			continue
		}
		if !slices.ContainsFunc(parseInts(inst.GPUIndexes), func(index int) bool { return slices.Contains(pin.gpus, index) }) {
			continue
		}
		if !planning.SameTenant(inst.TenantID, dep.TenantID) {
			if !slices.Contains(elsewhere, inst.DeploymentID) {
				elsewhere = append(elsewhere, inst.DeploymentID)
			}
			continue
		}
		if _, seen := states[inst.DeploymentID]; seen {
			continue
		}
		states[inst.DeploymentID] = holderState(inst)
		ids = append(ids, inst.DeploymentID)
	}
	if len(ids) == 0 && len(elsewhere) == 0 {
		return nil
	}
	// No read when every holder is another tenant's.
	names, err := c.store.DeploymentNames(ids)
	if err != nil {
		names = nil
	}
	holders := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		name := names[id].Name
		if name == "" {
			name = "deployment " + strconv.FormatUint(uint64(id), 10)
		}
		holders = append(holders, map[string]any{"deployment": name, "state": states[id]})
	}
	sort.SliceStable(holders, func(i, j int) bool { return holders[i]["deployment"].(string) < holders[j]["deployment"].(string) })
	// The cards as a list, as every other reason that names cards states
	// them; records written before were a joined text, which the console
	// still reads.
	params := map[string]any{"node": pin.node.DisplayName(), "gpus": slices.Clone(pin.gpus), "holders": holders}
	if len(elsewhere) > 0 {
		params["other_tenants"] = len(elsewhere)
	}
	return &scheduler.Reason{Code: scheduler.ReasonPinnedGPUsUnavailable, Params: params}
}

// holdsCards reports whether an instance row still holds its cards in the
// node's ledger: anything not stopped or failed, a sleeper included
// (store.AwakeGPUHolders and the sleepers a launch may not take).
func holdsCards(inst store.Instance) bool {
	return inst.State != proto.InstStopped && inst.State != proto.InstFailed
}

// holderState is the state a holder of pinned cards is named with: its
// lifecycle state, or sleeping for an instance whose engine sleeps.
func holderState(inst store.Instance) string {
	if inst.SleepLevel > 0 && planning.InstanceActive(inst.State) {
		return holderStateSleeping
	}
	return inst.State
}

// holderStateSleeping is the state of a holder whose engine sleeps on the
// cards; every other state is the instance's own (proto.Inst*).
const holderStateSleeping = "sleeping"

// pdRankRefusal is why a PD rank cannot start now, with the cards it was
// pinned to.
type pdRankRefusal struct {
	reason scheduler.Reason
	pinned []int
}

// recordPinnedRankRefusal records why a PD rank held its generation back,
// naming who holds the cards it was pinned to (recordPinnedRefusal). A nil
// refusal is a rank whose model is still arriving, which says so elsewhere.
func (c *Controller) recordPinnedRankRefusal(dep *store.Deployment, refusal *pdRankRefusal, at *rankPlace) {
	if refusal == nil {
		return
	}
	c.recordPinnedRefusal(dep, refusal.reason, at, pinnedCards{node: at.Node, gpus: refusal.pinned, refusal: refusal.reason})
}
