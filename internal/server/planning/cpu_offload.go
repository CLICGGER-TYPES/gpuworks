package planning

import (
	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// wholeCardCPUOffload is what the startup estimate of a whole-card launch
// deducts for weights kept in host memory: Engram tables, and the CPU weight
// offload (cpu_offload_gb). Nothing is deducted for a custom engine command,
// which may not run the managed parameters, or for a template that states
// runtime_weight_bytes, which already excludes what its launch keeps in host
// memory. A dGPU slice has its own startup budget (dgpuStartupBudgetFor).
func wholeCardCPUOffload(in Input, cfg *modelconfig.Config, weightBytes int64) estimate.CPUOffload {
	if in.VRAMLimitBytes > 0 || in.CustomCommand || in.RuntimeWeightBytes > 0 {
		return estimate.CPUOffload{}
	}
	var out estimate.CPUOffload
	out.HostTableBytes, out.ExpertWidth = hostTables(in, cfg, weightBytes)
	out.PerGPUBytes, out.ResidentBytes = layerOffload(in, cfg)
	return out
}

// hostTables is the size of the Engram tables a launch keeps in host memory and
// the expert width the remaining weights are padded by. vLLM pads, SGLang loads
// the plain shard. Without the width vLLM's figure would come out too low, so
// nothing is deducted. Tables as large as the whole checkpoint are not in it.
func hostTables(in Input, cfg *modelconfig.Config, weightBytes int64) (tables int64, expertWidth int) {
	tables = cfg.EngramTableBytes()
	if !in.EngramInHostMemory || tables == 0 || tables >= weightBytes {
		return 0, 0
	}
	if in.Engine != deploy.EngineVLLM {
		return tables, 0
	}
	if cfg.MoeIntermediateSize <= 0 {
		return 0, 0
	}
	return tables, cfg.MoeIntermediateSize
}

// layerOffload is the cpu_offload_gb deduction and the weight it can never
// reach. Both are zero where the deduction would be a guess: other arguments
// decide what is offloaded, or the config does not size the part the engine
// cannot offload, as with a vision or audio tower.
func layerOffload(in Input, cfg *modelconfig.Config) (perGPU, resident int64) {
	perGPU = deploy.CPUOffloadBytes(in.Engine, in.Quick)
	if perGPU <= 0 || in.CPUOffloadBudgetReplaced || cfg.HasMultimodalTower() {
		return 0, 0
	}
	resident = estimate.OffloadResidentBytes(cfg, in.Quick.Dtype)
	if resident <= 0 {
		return 0, 0
	}
	return perGPU, resident
}

// OffloadUncounted reports a whole-card launch that keeps weights in host
// memory while its startup estimate still counts them on the GPU, so the real
// need may be well below the figure shown.
func (p *LaunchPlan) OffloadUncounted() bool {
	in, out := p.Input, p.Output
	if in.VRAMLimitBytes > 0 || in.RuntimeWeightBytes > 0 || out.Breakdown.Source == "catalog" {
		return false
	}
	layers := deploy.CPUOffloadBytes(in.Engine, in.Quick) > 0 || in.CPUOffloadBudgetReplaced
	if layers && out.CPUOffload.PerGPUBytes == 0 {
		return true
	}
	return out.CPUOffload.HostTableBytes == 0 && (deploy.KeepsEngramInHostMemory(p.Resolved) || engramInHostByDefault(in, out.Config))
}

// engramInHostByDefault reports a vLLM launch that does not mention Engram for
// a model that has the tables, on a card where the engine then keeps them in
// host memory.
func engramInHostByDefault(in Input, cfg *modelconfig.Config) bool {
	if in.Engine != deploy.EngineVLLM || in.CustomCommand || !in.EngramPlacementUnstated || cfg.EngramTableBytes() == 0 || in.Node == nil {
		return false
	}
	vendor, _, _, _ := nodeGPUProfile(in.Node)
	return accelerator.EngramInHostByDefault(vendor)
}
