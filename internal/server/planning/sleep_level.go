package planning

import (
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/sleep"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// Every sleep order - an operator's for a deployment, a role or a replica, a
// schedule's, the automation's idle sleep, the residency arbiter's yield and
// an operator's yielding wake - takes its level and is written here, so the
// rule of which level a sleep lands at is stated once.
//
// A level is asked for as a preference (yieldpolicy.LevelAuto, LevelL1,
// LevelL2): auto sleeps at L1 and at L2 where a host cannot hold the weights
// an L1 sleep moves into its memory (L1HostMemoryRefusal); l1 is refused
// there instead; l2 needs no host memory but requires a runner without a
// known weight reload failure.

// SleepPreference is the preference an order's numeric level states: an
// explicit proto.SleepLevelL1 or proto.SleepLevelL2, and anything else (the
// automation's LevelAuto, 0) leaves the choice to the platform.
func SleepPreference(level int) string {
	switch level {
	case proto.SleepLevelL1:
		return yieldpolicy.LevelL1
	case proto.SleepLevelL2:
		return yieldpolicy.LevelL2
	}
	return yieldpolicy.LevelAuto
}

// ResolveSleepLevel is the level a sleep of the named instances of dep lands
// at for the preference pref, or why it may not: an L1 preference the hosts
// (SLEEP_HOST_MEMORY_INSUFFICIENT) or the instances' container memory limits
// (SLEEP_MEMORY_LIMIT_INSUFFICIENT) cannot hold is refused, an auto one falls
// back to L2 when the named instances' images allow it. host nil knows
// nothing of the hosts and refuses nothing for them.
func ResolveSleepLevel(st SleepLevelReader, dep *store.Deployment, named []store.Instance, pref string, host HostMemory) (int, *SleepRefusal) {
	if pref == yieldpolicy.LevelL2 {
		return resolveL2Sleep(dep, named)
	}
	refusal := l1MemoryLimitRefusal(st, dep, named)
	if refusal == nil {
		refusal = L1HostMemoryRefusal(st, dep, named, host)
	}
	switch {
	case refusal == nil:
		return proto.SleepLevelL1, nil
	case pref == yieldpolicy.LevelL1:
		return 0, refusal
	}
	return resolveL2Sleep(dep, named)
}

// SleepOrder is one sleep order for a deployment.
type SleepOrder struct {
	// Pref is the level preference (yieldpolicy.LevelAuto, LevelL1,
	// LevelL2).
	Pref string
	// Mode is the pause mode (proto.SleepModeWait or SleepModeAbort).
	Mode string
	// Held says an operator or a schedule ordered it: a request does not
	// wake the instances it puts to sleep (store.Instance.SleepHeld). A
	// sleep the platform chose (a yield) is not held, and leaves every
	// instance's hold as it was.
	Held bool
	// Instances names the instances ordered to sleep; nil orders the whole
	// deployment, whose awake sleepers are what an L1 sleep moves into host
	// memory. A whole-deployment order is held (store.OrderDeploymentSleep);
	// one that is not names every sleeper instead.
	Instances []string
	// Whole says the order sleeps every instance it names or none: a yield,
	// whose sleep makes room only when all of them sleep. Any other order
	// holds back in-flight instances: one whose wake has not landed is held
	// back (SleepOrdered.HeldBack) and the rest sleep.
	Whole bool
	// Sightings is when this server first saw each wake in flight
	// (lifecycle.Orders.Sightings): how long the guard holds an instance
	// back counts from it when the timeline does not place the wake order.
	Sightings WakeSightings
	// Record, when set, builds the timeline entry written in the same
	// transaction as the sleep order (store.WriteSleepOrder). It receives
	// the resolved SleepOrdered (its resolved Level and, when some instances
	// were held back, the instances put to sleep) and returns the entry to
	// write; an empty Code writes the order alone.
	Record func(SleepOrdered) store.EventRecord
}

// SleepOrdered is a sleep order written: the level it resolved to, and the
// instances it held back because their wake has not landed (each with the
// refusal a sleep of it alone would get).
type SleepOrdered struct {
	Level int
	// HeldBack are the instances held back; Instances, when there are any,
	// those the order put to sleep.
	HeldBack  []HeldBackInstance
	Instances []string
}

// OrderSleep writes a sleep order for dep at the level its preference
// resolves to (ResolveSleepLevel). A refusal - the deployment cannot sleep
// (SleepEligibility), every instance it names is still waking, or one is
// for a Whole order (WakeInFlightRefusal), or an L1 preference the hosts cannot hold - writes
// nothing. An instance still waking among others is held back and the order
// goes on for the rest: a deployment-wide order then names them, so the
// deployment as a whole is not under it. A wake past WakeLandingLimit holds
// nothing back and is recorded as WAKE_NOT_LANDED once the order is written.
// err is a store failure; an instance named that is no longer the
// deployment's is store.ErrNotFound. The caller holds the server's order lock
// (lifecycle.Orders.Lock).
//
// It is the one writer of sleep orders: no caller outside planning writes
// them to the store (the budget sleep_order_writes_outside_planning), so
// every sleep passes the guard against a wake in flight.
func OrderSleep(st SleepOrderStore, dep *store.Deployment, order SleepOrder, host HostMemory) (SleepOrdered, *SleepRefusal, error) {
	plan, refusal, err := prepareSleep(st, dep, order, host)
	if refusal != nil || err != nil || plan.result.Level == 0 {
		return SleepOrdered{}, refusal, err
	}
	var rec store.EventRecord
	if plan.order.Record != nil {
		rec = plan.order.Record(plan.result)
	}
	err = st.WriteSleepOrder(dep, plan.order.Instances, plan.result.Level, plan.order.Mode, plan.order.Held, rec)
	if err != nil {
		if refusal := sleepImageRefusal(err); refusal != nil {
			return SleepOrdered{}, refusal, nil
		}
		return SleepOrdered{}, nil, err
	}
	plan.recordSupersededWakes(st, dep)
	return plan.result, nil, nil
}

type preparedSleep struct {
	order  SleepOrder
	result SleepOrdered
	failed []WakingInstance
	named  []store.Instance
}

type sleepRecipientReads interface {
	wakeOrderReads
	DeploymentInstancesReader
}

type sleepPlanningReads interface {
	sleepRecipientReads
	SleepLevelReader
}

func prepareSleep(st sleepPlanningReads, dep *store.Deployment, order SleepOrder, host HostMemory) (preparedSleep, *SleepRefusal, error) {
	plan, refusal, err := prepareSleepRecipients(st, dep, order)
	if refusal != nil || err != nil || plan.order.Instances == nil && !plan.order.Held {
		return plan, refusal, err
	}
	plan.result.Level, refusal = ResolveSleepLevel(st, dep, plan.named, order.Pref, host)
	return plan, refusal, nil
}

func prepareSleepRecipients(st sleepRecipientReads, dep *store.Deployment, order SleepOrder) (preparedSleep, *SleepRefusal, error) {
	if code := SleepEligibility(dep); code != "" {
		return preparedSleep{}, &SleepRefusal{Code: code, Params: map[string]any{"engine": dep.Engine}}, nil
	}
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil {
		return preparedSleep{}, nil, err
	}
	if order.Instances == nil && !order.Held {
		order.Instances = instanceUUIDs(Sleepers(insts))
		if len(order.Instances) == 0 {
			return preparedSleep{}, nil, nil
		}
	}
	named := Sleepers(insts)
	if order.Instances != nil {
		named = instancesNamed(insts, order.Instances)
	}
	held, failed, err := WakesHeldBack(st, order.Sightings, dep.ID, insts, named, time.Now())
	if err != nil {
		return preparedSleep{}, nil, err
	}
	var out SleepOrdered
	if len(held) > 0 {
		named = withoutInstances(named, held)
		if len(named) == 0 || order.Whole {
			return preparedSleep{}, WakeInFlightRefusal(held), nil
		}
		out.HeldBack = heldBackOf(held)
		order.Instances = instanceUUIDs(named)
		out.Instances = order.Instances
	}
	return preparedSleep{order: order, result: out, failed: failed, named: named}, nil, nil
}

func (p preparedSleep) recordSupersededWakes(st eventWrites, dep *store.Deployment) {
	recordWakesNotLanded(st, dep, p.failed)
	// A sleep written over a failed wake supersedes it: its start goes, so a
	// later wake of the instance is not counted from it.
	for _, w := range p.failed {
		p.order.Sightings.Landed(dep.ID, w.Instance.UUID)
	}
}

// withoutInstances is insts less the waking ones.
func withoutInstances(insts []store.Instance, waking []WakingInstance) []store.Instance {
	drop := make(map[string]bool, len(waking))
	for _, w := range waking {
		drop[w.Instance.UUID] = true
	}
	var out []store.Instance
	for _, in := range insts {
		if !drop[in.UUID] {
			out = append(out, in)
		}
	}
	return out
}

// Err is the refusal as a product error, for a caller with no response of
// its own to write (the automation records the code on the timeline).
func (r *SleepRefusal) Err() error {
	fallback := "the sleep order was refused"
	switch r.Code {
	case sleep.CodeHostMemoryInsufficient:
		fallback = "the host memory cannot hold the weights an L1 sleep moves there"
	case messages.ErrorSleepMemoryLimitInsufficient, messages.ErrorSleepWakeInFlight, messages.ErrorSleepL2ImageUnsupported:
		fallback = messages.SleepRefusalFallback(r.Code)
	case sleep.CodeNotEnabled, sleep.CodeEngineUnsupported:
		fallback = "the deployment cannot sleep"
	}
	return messages.NewProductError(r.Code, fallback, r.Params)
}

// instancesNamed are the instances of insts the uuids name, in insts' order.
func instancesNamed(insts []store.Instance, uuids []string) []store.Instance {
	want := make(map[string]bool, len(uuids))
	for _, uuid := range uuids {
		want[uuid] = true
	}
	var out []store.Instance
	for _, in := range insts {
		if want[in.UUID] {
			out = append(out, in)
		}
	}
	return out
}

// l1MemoryLimitRefusal reads what L1MemoryLimitRefusal needs of dep: its
// model's weights (for instances with no record of their launch's), the CPU
// KV tier its stored launch runs with
// (deploy.StoredKVCPUTierBytes) and its engine's process memory
// (deploy.EngineProcessHostBytes). It reads nothing when no named instance
// was launched with a memory limit.
func l1MemoryLimitRefusal(reads SleepLevelReader, dep *store.Deployment, named []store.Instance) *SleepRefusal {
	limited := false
	for i := range named {
		limited = limited || named[i].MemoryLimit() > 0
	}
	if !limited {
		return nil
	}
	var modelWeightBytes int64
	if model, err := reads.GetModel(dep.ModelID); err == nil {
		modelWeightBytes = model.WeightBytes
	}
	quick, _, _ := deploymentLaunchSettings(dep)
	tier := deploy.StoredKVCPUTierBytes(dep.Engine, quick, LaunchSourceFromDeployment(dep).Overrides)
	return L1MemoryLimitRefusal(modelWeightBytes, tier, deploy.EngineProcessHostBytes(dep.Engine), named, func(in *store.Instance) string {
		if node, err := reads.NodeByID(in.NodeID); err == nil {
			return node.DisplayName()
		}
		return ""
	})
}
