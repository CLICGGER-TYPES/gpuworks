package estimate

import (
	"math"
	"testing"

	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// The loaded sizes are what vLLM 0.31 printed ("Model loading took") on A10
// cards with --cpu-offload-gb. The estimate must cover each of them without
// falling back to the undeducted shard.
func TestGPUWeightBytesCoversWhatVLLMLoaded(t *testing.T) {
	const g = float64(1 << 30)
	qwen14B := &modelconfig.Config{VocabSize: 151936, HiddenSize: 5120, TorchDtype: "bfloat16"}
	qwen06B := &modelconfig.Config{VocabSize: 151936, HiddenSize: 1024, TorchDtype: "bfloat16"}
	for _, tc := range []struct {
		name              string
		cfg               *modelconfig.Config
		weightGiB, offGiB float64
		shards, tp        int
		loaded, most      float64
	}{
		{"14B on one card", qwen14B, 27.51, 14, 1, 1, 13.37, 13.6},
		{"14B on TP 2 x PP 2", qwen14B, 27.51, 4, 4, 2, 2.87, 3.0},
		{"0.6B offloaded past its layers", qwen06B, 1.4, 1, 1, 1, 0.30, 0.62},
	} {
		offload := CPUOffload{PerGPUBytes: int64(tc.offGiB * g), ResidentBytes: OffloadResidentBytes(tc.cfg, "float16")}
		got := float64(offload.GPUWeightBytes(int64(tc.weightGiB*g), tc.shards, tc.tp)) / g
		if got < tc.loaded || got > tc.most {
			t.Errorf("%s: %.2f GiB per GPU, want between the %.2f loaded and %.2f", tc.name, got, tc.loaded, tc.most)
		}
	}
}

func TestGPUWeightBytesBounds(t *testing.T) {
	if got := (CPUOffload{ResidentBytes: gib}).GPUWeightBytes(8*gib, 2, 2); got != 4*gib {
		t.Errorf("no offload = %d, want the whole shard", got)
	}
	huge := CPUOffload{PerGPUBytes: math.MaxInt64, ResidentBytes: 2 * gib}
	if got := huge.GPUWeightBytes(8*gib, 2, 2); got != gib {
		t.Errorf("unbounded offload = %d, want the resident part of one TP rank", got)
	}
	// The resident part never exceeds the shard itself.
	if got := huge.GPUWeightBytes(gib, 1, 0); got != gib {
		t.Errorf("small model = %d, want its whole shard", got)
	}
}

func TestOffloadResidentBytesNeedsTheModelsDimensions(t *testing.T) {
	cfg := &modelconfig.Config{VocabSize: 1000, HiddenSize: 100, TorchDtype: "float32"}
	for dtype, want := range map[string]int64{"": 800_000, "auto": 800_000, "float32": 800_000, "bfloat16": 400_000} {
		if got := OffloadResidentBytes(cfg, dtype); got != want {
			t.Errorf("dtype %q = %d, want %d", dtype, got, want)
		}
	}
	if OffloadResidentBytes(nil, "") != 0 || OffloadResidentBytes(&modelconfig.Config{VocabSize: 10}, "") != 0 {
		t.Error("a config without the dimensions must leave the size unknown")
	}
}

func TestBreakdownDeductsCPUOffload(t *testing.T) {
	params := Params{WeightBytes: 16 * gib, ReserveBytes: gib, TP: 1, CPUOffloadTP: 1, GPUCapacityBytes: 16 * gib, GPUMemUtil: 0.75}
	whole := Compute(params)
	params.CPUOffload = CPUOffload{PerGPUBytes: 6 * gib, ResidentBytes: gib}
	offloaded := Compute(params)
	if whole.Fits || whole.PerGPUBytes != 17*gib || whole.CPUOffloadBytesPerGPU != 0 {
		t.Errorf("without offload: %+v", whole)
	}
	if !offloaded.Fits || offloaded.PerGPUBytes != 11*gib || offloaded.CPUOffloadBytesPerGPU != 6*gib || offloaded.KVPoolBytes != gib {
		t.Errorf("with offload: %+v", offloaded)
	}
	if offloaded.WeightBytes != 16*gib {
		t.Errorf("weight_bytes = %d, want the checkpoint's own size", offloaded.WeightBytes)
	}
}

// Loaded sizes of DeepSeek-V4.1-Flash on vLLM 0.31 with the Engram tables in
// host memory, "Model loading took" with weights of the real shapes.
func TestGPUWeightBytesOfDeepSeekWithHostTables(t *testing.T) {
	const g = float64(1 << 30)
	offload := CPUOffload{HostTableBytes: 202_758_032_400, ExpertWidth: 2304}
	for _, tc := range []struct {
		shards, tp   int
		loaded, most float64
	}{
		{4, 4, 78.84, 80},
		{2, 2, 140.67, 144},
	} {
		got := float64(offload.GPUWeightBytes(510_296_708_312, tc.shards, tc.tp)) / g
		if got < tc.loaded || got > tc.most {
			t.Errorf("TP %d: %.2f GiB per GPU, want between the %.2f loaded and %.2f", tc.tp, got, tc.loaded, tc.most)
		}
	}
	if got := offload.PaddingBytes(510_296_708_312, 2, 2); got != 0 {
		t.Errorf("TP 2 pads %d, want none: 1152 is a multiple of 128", got)
	}
	// A pipeline split does not narrow the experts.
	if got := offload.PaddingBytes(510_296_708_312, 4, 2); got != 0 {
		t.Errorf("TP 2 x PP 2 pads %d, want none", got)
	}
	if got := (CPUOffload{HostTableBytes: gib}).PaddingBytes(8*gib, 4, 4); got != 0 {
		t.Errorf("an engine that does not pad gets %d", got)
	}
}
