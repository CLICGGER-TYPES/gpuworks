package planning

import (
	"fmt"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// crossCPUWarnings warns a plan whose cards share a model (tensor or pipeline
// parallelism) while some pair of them talks across CPU sockets or NUMA nodes
// (topoparse.Spread, the judgement the scheduler places by). The scheduler already prefers cards of one
// NUMA node; this says so when there was no such choice, or when the cards
// were named. It only warns: the deployment runs, its throughput limited by
// that link.
func crossCPUWarnings(topo *topoparse.Topology, parallel parallelism.Spec, result scheduler.Result) []messages.Warning {
	if !result.OK || result.Plan == nil || len(result.Plan.GPUIndexes) < 2 {
		return nil
	}
	if parallel.Assigned(len(result.Plan.GPUIndexes)).World() < 2 {
		return nil
	}
	spread := topo.SpreadOf(result.Plan.GPUIndexes)
	if !spread.CrossesCPU() {
		return nil
	}
	groups := make([]string, 0, len(spread.NUMA))
	for _, g := range spread.NUMA {
		groups = append(groups, fmt.Sprintf("NUMA %d: %s", g.NUMA, joinInts(g.GPUs)))
	}
	pairs := make([]string, 0, len(spread.CrossCPUPairs))
	for _, p := range spread.CrossCPUPairs {
		pairs = append(pairs, fmt.Sprintf("%d–%d", p[0], p[1]))
	}
	return []messages.Warning{messages.NewWarning(messages.WarningPlanningGPUsCrossCPU, map[string]any{
		"gpus":       joinInts(result.Plan.GPUIndexes),
		"numa":       strings.Join(groups, "; "),
		"pairs":      strings.Join(pairs, ", "),
		"pair_count": len(spread.CrossCPUPairs),
	})}
}

func joinInts(values []int) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}
