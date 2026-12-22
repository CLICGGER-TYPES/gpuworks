package planning

import (
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// YieldRequest orders named instances of one occupant to sleep.
type YieldRequest struct {
	Deployment *store.Deployment
	Order      SleepOrder
}

// YieldForWake resolves the occupants of a yielding wake before it writes
// any sleep. Both the choices and their write (with each occupant's
// YIELDED_FOR_WAKE timeline entry) must succeed for every occupant. The
// caller holds the lifecycle order lock.
func YieldForWake(st YieldSleepStore, waking *store.Deployment, targets []YieldTarget, pref string, sightings WakeSightings, host HostMemory) ([]SleepOrdered, int, *SleepRefusal, error) {
	requests := make([]YieldRequest, 0, len(targets))
	for _, target := range targets {
		dep := target.Deployment
		members := instanceUUIDs(target.Members)
		wakes := OperatorSleepWakesOnRequest(dep)
		var record func(SleepOrdered) store.EventRecord
		if waking != nil {
			record = func(o SleepOrdered) store.EventRecord {
				return store.EventRecord{
					Kind: store.EventKindAutomation,
					Code: store.EventYieldedForWake,
					Params: map[string]any{
						"deployment": waking.Name, "for_deployment": waking.ID, "instances": members,
						"level": o.Level, "wake_on_request": wakes,
					},
				}
			}
		}
		requests = append(requests, YieldRequest{Deployment: dep, Order: SleepOrder{
			Pref: pref, Mode: proto.SleepModeWait, Held: !wakes,
			Instances: members, Whole: true, Sightings: sightings, Record: record,
		}})
	}
	return OrderYieldGroup(st, requests, host)
}

// OrderYieldGroup resolves and writes all the named holder sleeps together.
func OrderYieldGroup(st YieldSleepStore, requests []YieldRequest, host HostMemory) ([]SleepOrdered, int, *SleepRefusal, error) {
	if len(requests) == 0 {
		return nil, 0, nil, nil
	}
	plans := make([]preparedSleep, len(requests))
	candidates := make([]YieldCandidate, len(requests))
	for i, request := range requests {
		plan, refusal, err := prepareSleepRecipients(st, request.Deployment, request.Order)
		if refusal != nil || err != nil {
			return nil, i, refusal, err
		}
		plans[i] = plan
		candidates[i] = YieldCandidate{Deployment: request.Deployment, Members: plan.named, Pref: plan.order.Pref}
	}
	levels, index, refusal := ResolveYieldLevels(st, candidates, host)
	if refusal != nil {
		return nil, index, refusal, nil
	}
	writes := make([]store.YieldSleep, len(plans))
	for i, plan := range plans {
		plans[i].result.Level = levels[i]
		var rec store.EventRecord
		if plan.order.Record != nil {
			rec = plan.order.Record(plans[i].result)
		}
		writes[i] = store.YieldSleep{
			TenantID: requests[i].Deployment.TenantID, DeploymentID: requests[i].Deployment.ID,
			Instances: plan.order.Instances, Level: levels[i],
			Mode: plan.order.Mode, Held: plan.order.Held, Event: rec,
		}
	}
	index, err := st.OrderYieldSleeps(writes)
	if err != nil {
		if refusal := sleepImageRefusal(err); refusal != nil {
			return nil, index, refusal, nil
		}
		return nil, index, nil, err
	}
	results := make([]SleepOrdered, len(plans))
	for i, plan := range plans {
		plan.recordSupersededWakes(st, requests[i].Deployment)
		results[i] = plan.result
	}
	return results, 0, nil, nil
}

// YieldCandidate is one occupant and its sleep preference in a yield group.
type YieldCandidate struct {
	Deployment *store.Deployment
	Members    []store.Instance
	Pref       string
}

// ResolveYieldLevels uses one host memory budget across a group, both before
// draining and before writing the sleep orders. Occupants that can only use
// L1 get first claim on that memory. Results retain the input order.
func ResolveYieldLevels(st SleepLevelReader, candidates []YieldCandidate, host HostMemory) ([]int, int, *SleepRefusal) {
	sample := SnapshotHostMemory(host)
	reserved := map[string]int64{}
	if sample != nil {
		host = func(node string) (int64, int64, bool) {
			available, total, ok := sample(node)
			return available - reserved[node], total, ok
		}
	}
	var mandatory, flexible []int
	for i, candidate := range candidates {
		switch candidate.Pref {
		case yieldpolicy.LevelL1:
			mandatory = append(mandatory, i)
		case yieldpolicy.LevelL2:
			flexible = append(flexible, i)
		default:
			if _, refusal := resolveL2Sleep(candidate.Deployment, candidate.Members); refusal != nil {
				mandatory = append(mandatory, i)
			} else {
				flexible = append(flexible, i)
			}
		}
	}
	levels := make([]int, len(candidates))
	for _, i := range append(mandatory, flexible...) {
		candidate := candidates[i]
		level, refusal := ResolveSleepLevel(st, candidate.Deployment, candidate.Members, candidate.Pref, host)
		if refusal != nil {
			return nil, i, refusal
		}
		levels[i] = level
		if host != nil && level == proto.SleepLevelL1 {
			need, order := l1HostMemoryNeeds(st, candidate.Deployment, candidate.Members)
			for _, id := range order {
				if node, err := st.NodeByID(id); err == nil {
					reserved[node.UUID] += need[id]
				}
			}
		}
	}
	return levels, 0, nil
}

// AnyStarting reports whether any instance in insts has not started serving yet.
func AnyStarting(insts []store.Instance) bool {
	for i := range insts {
		if InstanceStarting(&insts[i]) {
			return true
		}
	}
	return false
}

// GroupedYieldHolder is one occupant deployment's replicas gathered from yield
// targets, with their combined starting/waking flags.
type GroupedYieldHolder struct {
	Deployment *store.Deployment
	Instances  []string
	Starting   bool
	Waking     bool
}

// GroupYieldTargets gathers targets by deployment and checks every occupant's
// sleep level before the residency arbiter starts draining or sleeping any.
func GroupYieldTargets(st SleepLevelReader, targets []YieldTarget, blocked bool, host HostMemory) ([]GroupedYieldHolder, bool) {
	at := map[uint]int{}
	var holders []GroupedYieldHolder
	var members [][]store.Instance
	for _, target := range targets {
		dep := target.Deployment
		index, ok := at[dep.ID]
		if !ok {
			index = len(holders)
			at[dep.ID] = index
			holders = append(holders, GroupedYieldHolder{Deployment: dep})
			members = append(members, nil)
		}
		h := &holders[index]
		members[index] = append(members[index], target.Members...)
		for _, member := range target.Members {
			h.Instances = append(h.Instances, member.UUID)
		}
		h.Starting = h.Starting || AnyStarting(target.Members)
		h.Waking = h.Waking || target.Waking
	}
	if !blocked {
		candidates := make([]YieldCandidate, len(holders))
		for i, h := range holders {
			candidates[i] = YieldCandidate{Deployment: h.Deployment, Members: members[i], Pref: h.Deployment.Policy().SleepLevel}
		}
		_, _, refusal := ResolveYieldLevels(st, candidates, host)
		blocked = refusal != nil
	}
	return holders, blocked
}

// PlaceBlockingReader is the narrow store surface PlaceBlockingTargets reads.
type PlaceBlockingReader interface {
	InstanceByUUID(uuid string) (*store.Instance, error)
	GetDeployment(id uint) (*store.Deployment, error)
}

// PlaceBlockingTargets resolves the awake holders (with no sleep ordered) that
// keep a replica waiting to be placed.
func PlaceBlockingTargets(st PlaceBlockingReader, holderUUIDs []string) []YieldTarget {
	deployments := map[uint]*store.Deployment{}
	var targets []YieldTarget
	for _, uuid := range holderUUIDs {
		in, err := st.InstanceByUUID(uuid)
		if err != nil || !HoldsCardsAwake(in) || InstanceSleepIntent(in) > 0 {
			continue
		}
		dep := deployments[in.DeploymentID]
		if dep == nil {
			dep, err = st.GetDeployment(in.DeploymentID)
			if err != nil {
				continue
			}
			deployments[in.DeploymentID] = dep
		}
		targets = append(targets, YieldTarget{Deployment: dep, Members: []store.Instance{*in}})
	}
	return targets
}
