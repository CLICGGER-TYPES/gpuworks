package planning

import (
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// wholeCardCPUOffload is the CPU weight offload (cpu_offload_gb) the startup
// estimate of a whole-card launch deducts. The full weights are kept where the
// deduction would be a guess:
//   - a custom engine command, which may not run the managed parameter;
//   - a template that states runtime_weight_bytes, which already excludes what
//     its launch keeps in host memory;
//   - a model whose config does not size the part the engine cannot offload,
//     such as one with a vision or audio tower.
//
// A dGPU slice has its own startup budget (dgpuStartupBudgetFor).
func wholeCardCPUOffload(in Input, cfg *modelconfig.Config) estimate.CPUOffload {
	if in.VRAMLimitBytes > 0 || in.CustomCommand || in.RuntimeWeightBytes > 0 {
		return estimate.CPUOffload{}
	}
	offload := deploy.CPUOffloadBytes(in.Engine, in.Quick)
	if offload <= 0 || cfg.HasMultimodalTower() {
		return estimate.CPUOffload{}
	}
	resident := estimate.OffloadResidentBytes(cfg, in.Quick.Dtype)
	if resident <= 0 {
		return estimate.CPUOffload{}
	}
	return estimate.CPUOffload{PerGPUBytes: offload, ResidentBytes: resident}
}

// OffloadUncounted reports a whole-card launch that keeps weights in host
// memory while its startup estimate still counts them on the GPU, so the real
// need may be well below the figure shown.
func (p *LaunchPlan) OffloadUncounted() bool {
	in, b := p.Input, p.Output.Breakdown
	if in.VRAMLimitBytes > 0 || in.RuntimeWeightBytes > 0 || b.Source == "catalog" {
		return false
	}
	return deploy.CPUOffloadBytes(in.Engine, in.Quick) > 0 && b.CPUOffloadBytesPerGPU == 0 ||
		deploy.KeepsEngramInHostMemory(p.Resolved)
}
