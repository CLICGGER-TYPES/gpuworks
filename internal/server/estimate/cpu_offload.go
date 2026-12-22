package estimate

import (
	"strings"

	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// CPUOffload is the engine's CPU weight offload as the startup estimate counts
// it. The zero value offloads nothing.
type CPUOffload struct {
	// PerGPUBytes is the weight each GPU's process may leave in host memory.
	PerGPUBytes int64
	// ResidentBytes is the part of one replica's weights the engine never
	// offloads (see OffloadResidentBytes), split over its TP ranks.
	ResidentBytes int64
}

// GPUWeightBytes is the weight one GPU holds: its shard of the replica's
// weights less what it offloads, but never less than the part that cannot be
// offloaded. shards is TP x PP and tp the tensor-parallel degree, since the
// resident part is split by TP only: a pipeline stage holds its whole share.
func (o CPUOffload) GPUWeightBytes(weightBytes int64, shards, tp int) int64 {
	shard := weightBytes / int64(max(shards, 1))
	if o.PerGPUBytes <= 0 {
		return shard
	}
	resident := min(o.ResidentBytes/int64(max(tp, 1)), shard)
	return max(shard-min(o.PerGPUBytes, shard), resident)
}

// OffloadResidentBytes is the weight vLLM keeps on the GPU whatever
// --cpu-offload-gb says: it offloads the parameters of decoder layers, never
// the token embedding or the output head. The two are counted separately even
// for a model that ties them, because the config read here does not say so,
// and too large a figure only withholds part of the deduction. Zero means the
// config does not give their size.
//
// Measured on vLLM 0.31: Qwen3-0.6B (tied, 0.29 GiB of embedding) loads
// 0.30 GiB with 1 GiB offloaded.
func OffloadResidentBytes(cfg *modelconfig.Config, dtype string) int64 {
	if cfg == nil || cfg.VocabSize <= 0 || cfg.HiddenSize <= 0 {
		return 0
	}
	if dtype == "" || dtype == "auto" {
		dtype = cfg.TorchDtype
	}
	width := int64(2)
	switch strings.TrimPrefix(strings.ToLower(dtype), "torch.") {
	case "float32", "fp32", "float":
		width = 4
	}
	return 2 * int64(cfg.VocabSize) * int64(cfg.HiddenSize) * width
}
