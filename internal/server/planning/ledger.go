// ledger.go is the derived allocation ledger: what a node's running instances
// have already committed, what a scheduler snapshot of that node looks like,
// and which of those instances could be slept to make room. There is no stored
// allocation table - every figure here is derived from instances, which is what
// keeps it from drifting away from what is actually running.

package planning

import (
	"encoding/json"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/internal/server/partitioncap"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// EvictSuggestion names a sleepable instance whose sleep would free GPU memory.
type EvictSuggestion struct {
	InstanceUUID string  `json:"instance_uuid"`
	DeploymentID uint    `json:"deployment_id"`
	Deployment   string  `json:"deployment"`
	GPUIndexes   []int   `json:"gpu_indexes"`
	FreesGiB     float64 `json:"frees_gib"`
}

// suggestEviction finds awake, sleepable instances whose sleep would free
// enough GPU memory for the request. It returns every awake, sleepable instance
// that the current preview can use to make room, or nil if sleeping would not
// help. Instances already asleep are not candidates: their memory is already
// released down to the residue, so sleeping them again frees nothing. Nor are
// the instances of tenants other than tenant, the launch's: the caller may
// put to sleep only its own tenant's deployments, and another tenant's are
// never named to it (ADR 0099 decision 7). The instance row states its
// tenant, so they are skipped without a read.
func suggestEviction(st NodeSnapshotReader, node *store.Node, req scheduler.Request, view ledgerView, tenant store.TenantID) []EvictSuggestion {
	if isNilReader(st) {
		return nil
	}
	insts, _ := st.InstancesForNode(node.ID)
	_, _, archFamily, _ := nodeGPUProfile(node)
	capacity := map[int]int64{}
	for _, g := range node.OwnedGPUs() {
		capacity[g.Index] = g.MemoryTotal
	}
	evicted := map[string]bool{}
	residue := newResidues(st)
	var sugg []EvictSuggestion
	for i := range insts {
		in := &insts[i]
		if in.State != proto.InstRunning && in.State != proto.InstStarting || view.excludes(in) || !SameTenant(in.TenantID, tenant) {
			continue
		}
		dep, err := st.GetDeployment(in.DeploymentID)
		if err != nil || !dep.Sleepable || InstanceAsleep(in) {
			continue
		}
		gis := parseInts(in.GPUIndexes)
		claim := instanceClaim(st, in, archFamily)
		var frees int64
		for _, gi := range gis {
			held := claim
			if held <= 0 {
				held = capacity[gi]
			}
			// Sleeping releases the claim down to the residue the sleeper keeps.
			if released := held - residue.of(in); released > 0 {
				frees += released
			}
		}
		evicted[in.UUID] = true
		sugg = append(sugg, EvictSuggestion{
			InstanceUUID: in.UUID, DeploymentID: dep.ID, Deployment: dep.Name, GPUIndexes: gis,
			FreesGiB: float64(frees) / (1 << 30),
		})
	}
	if len(sugg) == 0 {
		return nil
	}
	// Re-run the scheduler with those instances asleep: their claims become
	// residue, exactly as the ledger will charge them once they have slept.
	view.alsoAsleep = func(in *store.Instance) bool { return evicted[in.UUID] }
	snap := nodeSnapshot(st, node, true, "", view)
	if scheduler.Schedule(req, snap).OK {
		return sugg
	}
	return nil
}

// instanceClaim returns an instance's per-GPU memory claim: a dGPU memory-limited
// instance claims its limit plus what its partition backend lets the engine hold
// outside it (estimate.PartitionClaimBytes); a whole-GPU instance returns 0 (the
// caller treats that as claiming the full GPU).
//
// The claim comes from the same place admission takes it, so a shared GPU is
// not oversubscribed by an overhead the ledger forgot to charge. A backend
// charged the engine's reserve is charged as if the instance captures CUDA
// graphs: the stored spec carries no enforce_eager - only the resolved argv
// does - and a ledger that over-charges costs a co-tenant where one that
// under-charges oversubscribes the card.
//
// The utilization comes from the instance's own deployment configuration when it
// states one. A deployment that stated none - or has since been deleted - is
// charged the engine's own default, which is exactly what its engine is running
// at, read from the dictionary rather than written down here.
func instanceClaim(st deploymentReader, inst *store.Instance, archFamily string) int64 {
	spec := ledgerFactsOf(inst)
	if spec.MemoryClaimBytes > 0 {
		// Admitted onto a GPU shared by memory: the claim is the decision.
		return spec.MemoryClaimBytes
	}
	if spec.VRAMLimitBytes <= 0 {
		return 0
	}
	return estimate.PartitionClaimBytes(spec.VRAMLimitBytes, spec.PartitionBackend, func() int64 {
		return estimate.ReserveBytes(engineReserveBase(spec.Engine), archFamily, true, instanceGPUMemUtil(st, inst, spec.Engine))
	})
}

// ledgerFacts are the fields of an instance's desired state (a
// proto.InstanceDesiredState) the ledger charges by. A row without a claim
// reads 0 and is charged its whole GPU, which never oversubscribes it.
type ledgerFacts struct {
	Engine           string `json:"engine"`
	VRAMLimitBytes   int64  `json:"vram_limit_bytes"`
	PartitionBackend string `json:"partition_backend"`
	MemoryClaimBytes int64  `json:"memory_claim_bytes"`
}

func ledgerFactsOf(inst *store.Instance) ledgerFacts {
	var facts ledgerFacts
	if inst.DesiredStateJSON == "" || json.Unmarshal([]byte(inst.DesiredStateJSON), &facts) != nil {
		return ledgerFacts{}
	}
	return facts
}

// claim is instanceClaim with the deployment's gpu_mem_util from the rows
// the pass already holds, when it holds them.
func (r *residues) claim(inst *store.Instance, archFamily string) int64 {
	if r.gpuMemUtil == nil {
		return instanceClaim(r.st, inst, archFamily)
	}
	util, ok := r.gpuMemUtil(inst.DeploymentID)
	if !ok {
		return instanceClaim(r.st, inst, archFamily)
	}
	spec := ledgerFactsOf(inst)
	if spec.MemoryClaimBytes > 0 {
		return spec.MemoryClaimBytes
	}
	if spec.VRAMLimitBytes <= 0 {
		return 0
	}
	if util <= 0 {
		util = deploy.DefaultGPUMemUtil(spec.Engine)
	}
	return estimate.PartitionClaimBytes(spec.VRAMLimitBytes, spec.PartitionBackend, func() int64 {
		return estimate.ReserveBytes(engineReserveBase(spec.Engine), archFamily, true, util)
	})
}

func instanceGPUMemUtil(st deploymentReader, inst *store.Instance, engine string) float64 {
	if !isNilReader(st) {
		if dep, err := st.GetDeployment(inst.DeploymentID); err == nil {
			var quick deploy.LaunchConfig
			if json.Unmarshal([]byte(dep.QuickParams), &quick) == nil && quick.GPUMemUtil > 0 {
				return quick.GPUMemUtil
			}
		}
	}
	return deploy.DefaultGPUMemUtil(engine)
}

// NodeSnapshot builds the scheduler snapshot: per-GPU free/busy from the derived
// running-instance ledger (whole-GPU model pre-dGPU), topology, and filters.
// Whether the node may serve is a network decision the caller adds
// (Input.ServingUnavailable).
func NodeSnapshot(st NodeSnapshotReader, node *store.Node, dtypeOK bool, dtypeReason string) scheduler.NodeSnapshot {
	return nodeSnapshot(st, node, dtypeOK, dtypeReason, ledgerView{})
}

// explainForeignRelease runs after live placement and its holder diagnoses.
// A catalog resolver error from this hypothetical trial is not a live error.
func explainForeignRelease(node *store.Node, req scheduler.Request, snap scheduler.NodeSnapshot, out *Output) {
	if !canExplainForeignRelease(out.Result.Message) || out.PlacementError != nil ||
		out.Yield != nil || out.Reserved != nil || out.Held != nil {
		return
	}
	if reason := scheduler.ForeignReleaseRefusal(req, snap); reason != nil {
		reason.Params["node"] = node.DisplayName()
		out.Result.Message = *reason
	}
}

func canExplainForeignRelease(reason scheduler.Reason) bool {
	switch reason.Code {
	case scheduler.ReasonNoFreeGPU, scheduler.ReasonInsufficientEmptyGPUs, scheduler.ReasonInsufficientSharedGPUs:
		return true
	case scheduler.ReasonNoFit:
		// A no_fit that already accounts for foreign memory/headroom on a
		// shareable card gives a more specific explanation than replacing it.
		_, hasForeign := reason.Params["foreign_bytes"]
		_, hasHeadroom := reason.Params["foreign_headroom_bytes"]
		return !hasForeign && !hasHeadroom
	default:
		return false
	}
}

// ledgerView adjusts how the ledger reads a node's instances for one preview.
// The zero value reads them as they are.
type ledgerView struct {
	// alsoAsleep treats further instances as asleep, which is how the
	// eviction suggestion previews the ledger after the instances it proposes
	// have slept.
	alsoAsleep func(*store.Instance) bool
	// excludeDeployment leaves that deployment's instances out entirely: an
	// edit of a deployment is previewed as the launch that replaces them, so
	// the memory they hold now is not counted against it (Input.ExcludeDeploymentID).
	excludeDeployment uint
	// excludeInstance leaves that one instance out (Input.ExcludeInstanceUUID).
	excludeInstance string
	// servingUnavailable carries Input.ServingUnavailable into every snapshot
	// read through this view, so a re-plan cannot forget it.
	servingUnavailable bool
	// reserved says a sleeper keeps its whole claim rather than its residue:
	// it shares its cards by yield policy, but not with the deployment
	// being placed (reservedAgainst).
	reserved func(*store.Instance) bool
}

func (v ledgerView) excludes(in *store.Instance) bool {
	return (v.excludeDeployment != 0 && in.DeploymentID == v.excludeDeployment) ||
		(v.excludeInstance != "" && in.UUID == v.excludeInstance)
}

// nodeSnapshot is NodeSnapshot read through view.
func nodeSnapshot(st NodeSnapshotReader, node *store.Node, dtypeOK bool, dtypeReason string, view ledgerView) scheduler.NodeSnapshot {
	// Derived per-GPU allocation ledger (K8s model, no stored allocated table):
	// a whole-GPU instance claims the full memory; a dGPU memory-limited instance
	// claims its limit + context reserve, so several can share one GPU; a
	// sleeping instance of either kind keeps only its residue.
	allocations := gpuAllocations(st, node, view)
	partitionReports := partitioncap.Decode(PartitionNode(node))
	var gpus []scheduler.GPU
	// The deployment policy is read for the first card processes outside the
	// platform hold, once per snapshot: most nodes have none.
	var policy *store.DeploymentPolicy
	for _, g := range node.OwnedGPUs() {
		a := allocations[g.Index]
		var readyBackends []string
		for _, capability := range partitionReports.ForGPU(PartitionGPU(&g)) {
			if capability.Status == partitioncap.StatusReady {
				readyBackends = append(readyBackends, capability.Backend)
			}
		}
		foreignBytes, foreignShareable := foreignShare(node, &g)
		var foreignHeadroomBytes int64
		if foreignBytes > 0 {
			if policy == nil {
				var read store.DeploymentPolicy
				if !isNilReader(st) {
					read = st.DeploymentPolicy()
				}
				policy = &read
			}
			foreignHeadroomBytes = foreignHeadroom(*policy, g.MemoryTotal)
		}
		schedulable, foreign := node.CardTakesWork(g), g.HeldOutsidePlatform()
		// g is a copy of the stored card. Use the same admission policy to
		// learn whether outside processes alone withhold it.
		g.ForeignProcesses = ""
		gpus = append(gpus, scheduler.GPU{
			WholeGPUAllocated:    a.WholeGPUAllocated,
			ForeignBytes:         foreignBytes,
			ForeignHeadroomBytes: foreignHeadroomBytes,
			ForeignShareable:     foreignShareable,

			Index: g.Index, MemoryTotal: g.MemoryTotal, AllocatedBytes: a.AllocatedBytes, SleepingBytes: a.SleepingBytes,
			NUMANode: g.NUMANode, Schedulable: schedulable, HeldOutsidePlatform: foreign, HeldByHolder: g.HeldByHolder(),
			BlockedByForeignUse: foreign && !schedulable && node.CardTakesWork(g),
			RuntimeRefusal:      CardRuntimeRefusal(node, g),
			Degraded:            accelerator.HealthDegraded(g.HealthStatus),
			PartitionBackends:   readyBackends,
			SharedByMemory:      accelerator.SharedByMemory(node.VendorOf(g)),
		})
	}
	vendor, _, _, _ := nodeGPUProfile(node)
	var topo *topoparse.Topology
	if !isNilReader(st) {
		topo = topoparse.ParseJSON(st.NodeTopologyJSON(node.ID))
	}
	return scheduler.NodeSnapshot{
		UUID:     node.UUID,
		Vendor:   vendor,
		Kernel:   node.Kernel,
		GPUs:     gpus,
		Topology: topo,
		// A node whose runtime cannot run instances (it cannot hand a
		// container the accelerators, or never came up) is not refused
		// here: the platform cordons it (Node.RuntimeGPUBlocked), because
		// the operator must be able to override that, and a gate in the
		// snapshot they could not.
		DtypeSupported:        dtypeOK,
		DtypeReason:           dtypeReason,
		DiskAvailBytes:        modelDiskAvailable(node),
		RuntimeDiskAvailBytes: runtimeDiskAvailable(node),
		ServingUnavailable:    view.servingUnavailable,
	}
}

// modelDiskAvailable reads the agent's statfs snapshot for the filesystem that
// actually holds model weights. A missing or invalid snapshot is deliberately
// reported as unknown (zero), so scheduling does not mistake the node root
// disk total for free model capacity.
func modelDiskAvailable(node *store.Node) int64 {
	if node == nil || strings.TrimSpace(node.PathUsage) == "" {
		return 0
	}
	var paths []proto.PathUsage
	if err := json.Unmarshal([]byte(node.PathUsage), &paths); err != nil {
		return 0
	}
	for _, path := range paths {
		if path.Kind == "models" && path.AvailableBytes > 0 {
			return path.AvailableBytes
		}
	}
	return 0
}

func runtimeDiskAvailable(node *store.Node) int64 {
	if node == nil || strings.TrimSpace(node.PathUsage) == "" {
		return 0
	}
	kind := strings.ToLower(strings.TrimSpace(node.RuntimeDriver))
	// The kind a driver reports its image store under is its own name.
	if kind != "udocker" && kind != "docker" && kind != proto.RuntimeDriverHost {
		return 0
	}
	var paths []proto.PathUsage
	if err := json.Unmarshal([]byte(node.PathUsage), &paths); err != nil {
		return 0
	}
	for _, path := range paths {
		if path.Kind == kind && path.AvailableBytes > 0 {
			return path.AvailableBytes
		}
	}
	return 0
}

// GPUAllocation is the derived scheduler ledger for one physical GPU.
// AllocatedBytes is what awake instances claim; SleepingBytes is the residue
// sleeping instances keep. Both kinds are listed in Instances. The two are
// capped at the card's memory; Overcommitted says what the instances are
// charged, uncapped, is more than that.
type GPUAllocation struct {
	WholeGPUAllocated bool

	AllocatedBytes int64
	SleepingBytes  int64
	Instances      []store.Instance
	// Overcommitted says the card is charged more than its memory: placement
	// and wake admission keep it from happening, so it is a fault the
	// residency arbiter corrects (ADR 0059, 2026-12-09 amendment).
	Overcommitted bool
}

// GPUAllocations derives per-GPU claims from non-terminal instances. It is the
// shared source for scheduling and the read-only GPU inventory API.
func GPUAllocations(st GPUAllocationsReader, node *store.Node) map[int]GPUAllocation {
	return gpuAllocations(st, node, ledgerView{})
}

func gpuAllocations(st GPUAllocationsReader, node *store.Node, view ledgerView) map[int]GPUAllocation {
	if isNilReader(st) || node == nil {
		return map[int]GPUAllocation{}
	}
	instances, _ := st.InstancesForNode(node.ID)
	return allocateInstances(st, node, instances, view, newResidues(st), func(in *store.Instance) bool { return chargesResidue(st, in) })
}

// allocateInstances charges a node's instances to its GPUs: the arithmetic
// of the ledger, apart from where the instances come from (one node's read,
// or the fleet's single pass, FleetCards) and how a confirmed sleeper is told
// (sleeper: chargesResidue, or the same test over rows already in hand).
func allocateInstances(st deploymentReader, node *store.Node, instances []store.Instance, view ledgerView, residue *residues, sleeper func(*store.Instance) bool) map[int]GPUAllocation {
	result := map[int]GPUAllocation{}
	if node == nil {
		return result
	}
	capacity := map[int]int64{}
	for _, gpu := range node.OwnedGPUs() {
		capacity[gpu.Index] = gpu.MemoryTotal
	}
	// charged is what each card is charged before the caps below.
	charged := map[int]int64{}
	// The node is homogeneous, so one architecture describes every claim on it.
	_, _, archFamily, _ := nodeGPUProfile(node)
	for _, instance := range instances {
		if !holdsClaim(&instance) || view.excludes(&instance) {
			continue
		}
		// A wake order is conservative until the agent reports awake: the
		// instance's intent is already zero while the observed level may still
		// be L1/L2, so the full claim remains reserved.
		asleep := (view.alsoAsleep != nil && view.alsoAsleep(&instance)) ||
			(sleeper(&instance) && (view.reserved == nil || !view.reserved(&instance)))
		claim := residue.claim(&instance, archFamily)
		for _, gpuIndex := range parseInts(instance.GPUIndexes) {
			allocation := result[gpuIndex]
			switch {
			case asleep:
				// A sleeper has given the card up down to its residue, whether it
				// held the whole GPU or a memory-limited slice of it.
				left := residue.of(&instance)
				allocation.SleepingBytes += left
				charged[gpuIndex] += left
			case claim > 0:
				allocation.AllocatedBytes += claim
				charged[gpuIndex] += claim
			default:
				allocation.AllocatedBytes = capacity[gpuIndex]
				allocation.WholeGPUAllocated = true
				charged[gpuIndex] += capacity[gpuIndex]
			}
			allocation.Overcommitted = capacity[gpuIndex] > 0 && charged[gpuIndex] > capacity[gpuIndex]
			if allocation.AllocatedBytes > capacity[gpuIndex] {
				allocation.AllocatedBytes = capacity[gpuIndex]
			}
			if allocation.AllocatedBytes+allocation.SleepingBytes > capacity[gpuIndex] {
				allocation.SleepingBytes = capacity[gpuIndex] - allocation.AllocatedBytes
			}
			allocation.Instances = append(allocation.Instances, instance)
			result[gpuIndex] = allocation
		}
	}
	return result
}

// chargesResidue is the ledger's single test for a confirmed sleeper: ordered
// to sleep, at a sleep level (reportedSleep, so a multi-node replica's
// followers give their cards up with their leader), and answering the current
// sleep command generation (sleepOrderGenLanded). An ordered sleep that has
// not taken effect, a wake in flight, a sleep ordered over an unlanded wake
// whose stale report answers an older generation, and an uncertain failed
// transition all retain the full GPU claim.
func chargesResidue(st DeploymentInstancesReader, in *store.Instance) bool {
	if in == nil || in.State != proto.InstRunning || InstanceSleepIntent(in) == 0 {
		return false
	}
	level, observedGen := reportedSleep(st, in)
	return level > 0 && sleepOrderGenLanded(in.DesiredSleepGen, observedGen)
}

// NodeTopology parses the stored topology JSON for a node.
func NodeTopology(st interface{ NodeTopologyJSON(uint) string }, nodeID uint) *topoparse.Topology {
	if isNilReader(st) {
		return nil
	}
	return topoparse.ParseJSON(st.NodeTopologyJSON(nodeID))
}
