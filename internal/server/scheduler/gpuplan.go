package scheduler

import (
	serverestimate "gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// placement is one admissible candidate: the GPU group, how well it is
// connected, and the per-GPU memory the plan reports for it.
type placement struct {
	group          []int
	conn           string
	topoScore      int
	need           int64
	estimateBudget int64
	claim          int64 // per-GPU claim on GPUs shared by memory (sharedClaim)
	prefer         int64 // placement contract ordering key (CandidateEvaluation.Preference)
}

// plan enumerates candidate group sizes on this node and, for each, selects the best group
// of free GPUs by interconnect quality. It returns one candidate plan per viable
// group size plus the rejected options, in the order they were considered, so the
// explanation can name the option that was actually binding.
func plan(req Request, node NodeSnapshot) ([]Plan, []Rejected) {
	var plans []Plan
	var rejected []Rejected

	// A dGPU memory-limited deployment shares a GPU; its per-GPU need is the
	// limit plus context reserve. Shared deployments use one card.
	groupSizes := allowedTPs(req, countSchedulable(node.GPUs))
	if req.PerGPULimitBytes > 0 {
		groupSizes = []int{1}
	}

	// GPUs whose live allocation mode is usable at all. Model memory is applied
	// per candidate: an opt-in placement contract may replace the generic
	// weight-derived estimate once it sees the concrete group.
	eligible := allowedGPUs(usableGPUs(node.GPUs, req, 0), req.AllowedGPUIndexes)

	for _, groupSize := range groupSizes {
		// The tensor degree must divide the attention head count (when known) for valid sharding.
		if heads := headTP(req, groupSize); req.HeadCount > 0 && req.HeadCount%heads != 0 {
			rejected = append(rejected, Rejected{TP: groupSize, Reason: reasonTPNotDivisible(heads, req.HeadCount)})
			continue
		}
		if len(eligible) < groupSize {
			rejected = append(rejected, Rejected{TP: groupSize, Reason: reasonInsufficientGPUs(req, groupSize, reportNeed(req, groupSize, 0), len(eligible))})
			continue
		}
		placed, reason, ok := admit(req, node, eligible, groupSize)
		if !ok {
			rejected = append(rejected, Rejected{GPUIndexes: placed.group, TP: groupSize, Reason: reason})
			continue
		}
		reasons := []Reason{{Code: topologyReasonCode(placed.conn), Params: groupParams(req, groupSize), Score: placed.topoScore}}
		if placed.prefer != 0 {
			reasons = append(reasons, Reason{Code: ReasonPlacementPreference,
				Params: map[string]any{"preference": placed.prefer, "count": len(placed.group)}})
		}
		plans = append(plans, Plan{
			GPUIndexes:          placed.group,
			TP:                  groupSize,
			PerGPUBytes:         placed.need,
			EstimateOverBudget:  placed.estimateBudget > 0,
			EstimateBudgetBytes: placed.estimateBudget,
			ClaimBytes:          placed.claim,
			Preference:          placed.prefer,
			Reasons:             reasons,
		})
	}
	return plans, rejected
}

// admit decides whether one group size can be placed on this node. The chosen group is
// the best-connected one that qualifies; when its memory is short the planner
// retries the same size across the whole pool before rejecting it, because another
// combination of the same size may fit.
func admit(req Request, node NodeSnapshot, pool []GPU, groupSize int) (placement, Reason, bool) {
	placed, evaluation, reason, ok := pick(req, node, pool, groupSize)
	if !ok {
		return placement{}, reason, false
	}
	if reason := partitionStartupRefusal(req, pool, groupSize, evaluation.GPUMemoryBytesPerDevice); reason.Code != "" {
		return placed, reason, false
	}
	cReq := candidateRequest(req, evaluation.GPUMemoryBytesPerDevice)
	need := admitNeed(cReq, groupSize, evaluation.GPUMemoryBytesPerDevice)
	if fits(cReq, pool, placed.group, need) {
		return placement{group: placed.group, conn: placed.conn, topoScore: placed.topoScore, prefer: evaluation.Preference,
			need: reportNeed(cReq, groupSize, evaluation.GPUMemoryBytesPerDevice), claim: sharedClaim(cReq, pool, placed.group, need)}, Reason{}, true
	}

	memoryPool := usableGPUs(pool, cReq, need)
	if len(memoryPool) < groupSize {
		if reason, blocked := sleepResidueBlock(cReq, pool, groupSize, need); blocked {
			return placement{group: placed.group}, reason, false
		}
		// The rejection names the group that came closest, the one its
		// figures describe, not the best-connected group tried first.
		// An explicit per-device requirement is a hard placement contract.
		// Only the weight-derived estimate can miss a host offload.
		estimated := evaluation.GPUMemoryBytesPerDevice == 0
		group := roomiestGroup(cReq, pool, groupSize)
		// Only an exact group fixes every card. A larger selection is a
		// pool from which the scheduler still has to choose a fitting group.
		chosen := req.Consent.CardsChosen && len(req.AllowedGPUIndexes) == groupSize
		var budget int64
		if estimated {
			var blocked Reason
			budget, blocked = wholeCardBudget(cReq, pool, group)
			if chosen && blocked.Code != "" {
				return placement{group: group}, blocked, false
			}
		}
		// There is no upper bound on an estimate for a chosen group.
		if budget > 0 && chosen {
			placed.need, placed.prefer = need, evaluation.Preference
			placed.estimateBudget = budget
			return placed, Reason{}, true
		}
		shortfall := reasonMemoryShortfall(cReq, pool, groupSize, need, estimated)
		shortfall.ManualGPUSelection = budget > 0
		return placement{group: group}, shortfall, false
	}
	retry, retryEvaluation, reason, ok := pick(req, node, memoryPool, groupSize)
	if !ok {
		return placement{group: retry.group}, reason, false
	}
	if reason := partitionStartupRefusal(req, memoryPool, groupSize, retryEvaluation.GPUMemoryBytesPerDevice); reason.Code != "" {
		return retry, reason, false
	}
	retryReq := candidateRequest(req, retryEvaluation.GPUMemoryBytesPerDevice)
	retryNeed := admitNeed(retryReq, groupSize, retryEvaluation.GPUMemoryBytesPerDevice)
	if !fits(retryReq, memoryPool, retry.group, retryNeed) {
		return placement{group: retry.group}, reasonMemoryShortfall(retryReq, memoryPool, groupSize, retryNeed, retryEvaluation.GPUMemoryBytesPerDevice == 0), false
	}
	return placement{group: retry.group, conn: retry.conn, topoScore: retry.topoScore, prefer: retryEvaluation.Preference,
		need: reportNeed(retryReq, groupSize, retryEvaluation.GPUMemoryBytesPerDevice), claim: sharedClaim(retryReq, memoryPool, retry.group, retryNeed)}, Reason{}, true
}

// wholeCardBudget returns the binding admission budget, or zero if any
// selected GPU fails a gate other than the estimate. Checking the engine's
// reservation at that budget keeps sleeping allocations protected.
func wholeCardBudget(req Request, pool []GPU, group []int) (int64, Reason) {
	if req.PerGPULimitBytes > 0 || len(group) == 0 {
		return 0, Reason{}
	}
	cards := selectGPUsByIndex(pool, group)
	if len(cards) != len(group) {
		return 0, Reason{}
	}
	limit := cards[0].CapacityFor(req)
	for _, gpu := range cards {
		budget := gpu.CapacityFor(req)
		if gpu.SharedByMemory || gpu.HeldOutsidePlatform || budget <= 0 {
			return 0, Reason{}
		}
		if !gpu.UsableFor(req, budget) {
			// A sleeper may block the reservation even when the estimate
			// itself would have been waived on this card.
			reason, _ := sleepResidueBlock(req, []GPU{gpu}, 1, budget)
			return 0, reason
		}
		limit = min(limit, budget)
	}
	return limit, Reason{}
}

// candidateRequest returns the request under which one candidate's memory
// requirement is admitted and explained. When ContractUsesFullCard is set and
// the placement contract declares a per-device memory requirement, whole-GPU
// admission compares against the full card rather than the engine profile's
// placeholder default utilization.
func candidateRequest(req Request, contract int64) Request {
	if contract > 0 && req.ContractUsesFullCard && req.PerGPULimitBytes == 0 {
		req.GPUMemUtil = 1
		req.fullCardContract = true
	}
	return req
}

func partitionStartupRefusal(req Request, pool []GPU, tp int, contract int64) Reason {
	if req.PerGPULimitBytes <= 0 {
		return Reason{}
	}
	if contract > req.PerGPULimitBytes {
		return reasonInsufficientGPUs(req, tp, contract, len(usableGPUs(pool, req, contract)))
	}
	// A measured placement contract replaces the estimate and has already
	// been checked against the slice's absolute limit.
	if contract > 0 || req.DGPUStartupBudgetBytes <= 0 {
		return Reason{}
	}
	shards := max(req.Parallel.Assigned(tp).World(), 1)
	perGPUWeight := req.WeightBytes / int64(shards)
	if req.DGPUStartupOffloadBytes > 0 {
		perGPUWeight = max(perGPUWeight-req.DGPUStartupOffloadBytes, 0)
	}
	required := perGPUWeight + serverestimate.RequiredPerGPUBytes(0, req.MMEncoderBytes, reserveFor(req), shards)
	if required <= req.DGPUStartupBudgetBytes {
		return Reason{}
	}
	return reasonDGPUStartupBudget(required, req.DGPUStartupBudgetBytes, req.PerGPULimitBytes)
}

// sharedClaim is the per-GPU claim of a placed group whose GPUs are shared by
// memory, zero otherwise.
func sharedClaim(req Request, pool []GPU, group []int, need int64) int64 {
	var claim int64
	for _, gpu := range selectGPUsByIndex(pool, group) {
		if gpu.SharedByMemory {
			claim = max(claim, gpu.Claim(req, need))
		}
	}
	return claim
}

// pick selects the best-connected group of tp GPUs from a pool and applies the
// optional placement contract to it.
func pick(req Request, node NodeSnapshot, pool []GPU, tp int) (placement, CandidateEvaluation, Reason, bool) {
	group, conn, topoScore := selectGroup(pool, tp, node.Topology)
	evaluation := evaluateCandidate(req, selectGPUsByIndex(pool, group))
	if evaluation.RejectionReason != "" {
		return placement{group: group}, evaluation, reasonPlacementRejected(evaluation.RejectionReason), false
	}
	return placement{group: group, conn: conn, topoScore: topoScore}, evaluation, Reason{}, true
}

// roomiestGroup is the tp qualifying GPUs with the most capacity for this
// request: the group a memory shortfall describes (bindingUsableCapacity).
func roomiestGroup(req Request, pool []GPU, tp int) []int {
	qualifying := qualifyingByCapacity(req, pool)
	if len(qualifying) > tp {
		qualifying = qualifying[:tp]
	}
	return indexesOf(qualifying)
}

func fits(req Request, pool []GPU, group []int, need int64) bool {
	for _, gpu := range selectGPUsByIndex(pool, group) {
		if !gpu.UsableFor(req, need) {
			return false
		}
	}
	return true
}

// reportNeed is the per-GPU requirement a plan states for the deploy UI. A
// placement contract may have measured a different layout than the weight-derived
// estimate.
//
// A memory-limited deployment is charged its limit plus what its partition
// backend lets the engine hold outside it (estimate.PartitionClaimBytes). That
// is what planning's ledger records against the GPU for a running instance, so
// admission and the inventory cannot disagree about what a shared instance
// costs.
func reportNeed(req Request, tp int, contract int64) int64 {
	if req.PerGPULimitBytes > 0 {
		return serverestimate.PartitionClaimBytes(req.PerGPULimitBytes, req.PartitionBackend, func() int64 { return reserveFor(req) })
	}
	if contract > 0 {
		return contract
	}
	return perGPUNeed(req, tp)
}

// admitNeed is what admission is measured against. A shareable deployment is
// admitted against its limit, never against a contract that asks for more memory
// than the deployment may claim.
func admitNeed(req Request, tp int, contract int64) int64 {
	if req.PerGPULimitBytes > 0 {
		return reportNeed(req, tp, 0)
	}
	return reportNeed(req, tp, contract)
}

func evaluateCandidate(req Request, candidate []GPU) CandidateEvaluation {
	if req.EvaluateCandidate == nil {
		return CandidateEvaluation{}
	}
	return req.EvaluateCandidate(candidate)
}

// allowedGPUs narrows a pool to the GPUs a request names. An empty list means
// the request named none, which is a request for every GPU rather than for no
// GPU at all.
func allowedGPUs(values []GPU, allowed []int) []GPU {
	if len(allowed) == 0 {
		return values
	}
	filtered := make([]GPU, 0, len(values))
	for _, gpu := range values {
		if containsInt(allowed, gpu.Index) {
			filtered = append(filtered, gpu)
		}
	}
	return filtered
}

func selectGPUsByIndex(values []GPU, indexes []int) []GPU {
	result := make([]GPU, 0, len(indexes))
	for _, index := range indexes {
		for _, gpu := range values {
			if gpu.Index == index {
				result = append(result, gpu)
				break
			}
		}
	}
	return result
}

func containsInt(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// selectGroup chooses tp GPUs from eligible, preferring (1) a subset of a
// fast-interconnect clique, (2) same-NUMA GPUs, (3) any. Returns the indexes, a
// connectivity tag, and the topology score contribution.
func selectGroup(eligible []GPU, tp int, topo *topoparse.Topology) ([]int, string, int) {
	idx := indexesOf(eligible)
	if tp == 1 {
		return idx[:1], "single", 0
	}

	// (1) Fast-interconnect clique subset.
	if topo != nil {
		for _, clique := range fastCliques(topo) {
			inClique := intersectPreserve(idx, clique)
			if len(inClique) >= tp {
				return inClique[:tp], "nvlink", 30
			}
		}
	}
	// (2) same NUMA node.
	byNUMA := map[int][]int{}
	numaOf := map[int]int{}
	for _, g := range eligible {
		byNUMA[g.NUMANode] = append(byNUMA[g.NUMANode], g.Index)
		numaOf[g.Index] = g.NUMANode
	}
	for numa, gs := range byNUMA {
		if numa >= 0 && len(gs) >= tp {
			return gs[:tp], "numa", 10
		}
	}
	// (3) any — cross-NUMA/PCIe.
	return idx[:tp], "cross", -10
}

func fastCliques(topo *topoparse.Topology) [][]int {
	if topo == nil {
		return nil
	}
	if len(topo.FastCliques) > 0 {
		return topo.FastCliques
	}
	return topo.NVLinkCliques
}

func topologyReasonCode(conn string) string {
	switch conn {
	case "nvlink":
		return ReasonTopologyNVLink
	case "numa":
		return ReasonTopologyNUMA
	case "cross":
		return ReasonTopologyCross
	default:
		return ReasonTopologySingle
	}
}

func indexesOf(gpus []GPU) []int {
	out := make([]int, len(gpus))
	for i, g := range gpus {
		out[i] = g.Index
	}
	return out
}

// intersectPreserve returns the elements of a that are in b, preserving a's order.
func intersectPreserve(a, b []int) []int {
	set := make(map[int]bool, len(b))
	for _, x := range b {
		set[x] = true
	}
	var out []int
	for _, x := range a {
		if set[x] {
			out = append(out, x)
		}
	}
	return out
}
