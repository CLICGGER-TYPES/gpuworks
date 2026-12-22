package estimate

import (
	"strings"

	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// CPUOffload is the engine's CPU weight offload as the startup estimate counts
// it. The zero value offloads nothing.
type CPUOffload struct {
	// HostTableBytes is the part of one replica's weights that never reaches a
	// GPU: Engram tables the engine keeps in host memory.
	HostTableBytes int64
	// ExpertWidth is the feed-forward width of one routed expert when the
	// engine pads each TP rank's part of it (see PaddingBytes), zero when it
	// does not.
	ExpertWidth int
	// PerGPUBytes is the weight each GPU's process may leave in host memory.
	PerGPUBytes int64
	// ResidentBytes is the part of one replica's weights the engine never
	// offloads (see OffloadResidentBytes), split over its TP ranks.
	ResidentBytes int64
}

// GPUWeightBytes is the weight one GPU holds: its shard of the replica's
// weights outside the host tables and its padding, less what it offloads, but never less than the part that cannot be
// offloaded. shards is TP x PP and tp the tensor-parallel degree, since the
// resident part is split by TP only: a pipeline stage holds its whole share.
func (o CPUOffload) GPUWeightBytes(weightBytes int64, shards, tp int) int64 {
	shard := o.shardBytes(weightBytes, shards) + o.PaddingBytes(weightBytes, shards, tp)
	if o.PerGPUBytes <= 0 {
		return shard
	}
	resident := min(o.ResidentBytes/int64(max(tp, 1)), shard)
	return max(shard-min(o.PerGPUBytes, shard), resident)
}

func (o CPUOffload) shardBytes(weightBytes int64, shards int) int64 {
	return max(weightBytes-o.HostTableBytes, 0) / int64(max(shards, 1))
}

// expertWidthMultiple is what vLLM rounds a rank's part of the expert width up
// to on NVIDIA for FP4 experts.
const expertWidthMultiple = 128

// PaddingBytes is what a GPU's weights grow by when the engine rounds its part
// of the expert width up. The whole shard is scaled, although only the experts
// (95% of DeepSeek-V4.1-Flash outside its Engram tables) are padded.
//
// Measured on vLLM 0.31 with DeepSeek-V4.1-Flash, whose experts are 2304 wide:
// at TP 4 a rank allocates 640 for its 576 and loads 78.84 GiB where the shard
// is 71.6; at TP 2 its 1152 needs no padding.
func (o CPUOffload) PaddingBytes(weightBytes int64, shards, tp int) int64 {
	if o.ExpertWidth <= 0 {
		return 0
	}
	tp = max(tp, 1)
	part := (o.ExpertWidth + tp - 1) / tp
	padded := (part + expertWidthMultiple - 1) / expertWidthMultiple * expertWidthMultiple
	return int64(float64(o.shardBytes(weightBytes, shards)) * float64(padded*tp-o.ExpertWidth) / float64(o.ExpertWidth))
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
