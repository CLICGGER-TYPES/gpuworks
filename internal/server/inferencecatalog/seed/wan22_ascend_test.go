package seed

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/placement"
)

func TestWan22AscendOffloadPlacement(t *testing.T) {
	_, spec := catalogSpec(t, "wan-ai/wan2.2-t2v-a14b-diffusers", "bf16-vllm-ascend-910b-32gb-4npu-tp")
	if !slices.Contains(spec.Args, "--enable-cpu-offload") || slices.Contains(spec.Args, "--enable-layerwise-offload") {
		t.Fatalf("expected component CPU offload, got %v", spec.Args)
	}

	for _, tc := range []struct {
		name              string
		cards, nodes, gib int
		accept            bool
	}{
		{"four 32 GiB cards", 4, 1, 32, true},
		{"too many cards", 5, 1, 32, false},
		{"multiple nodes", 4, 2, 32, false},
		{"too little memory", 4, 1, 16, false},
		{"one 64 GiB card", 1, 1, 64, false},
		{"two 64 GiB cards", 2, 1, 64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gpu := placement.GPU{Count: tc.cards, NNodes: tc.nodes, MinMemoryGiB: float64(tc.gib), Vendor: "ascend"}
			result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, gpu)
			if err != nil || (result.Reason == "") != tc.accept {
				t.Fatalf("placement %+v: result %+v, err %v", gpu, result, err)
			}
			if tc.accept && (result.Variables["TP_SIZE"] != int64(4) || result.GPUMemoryMiBPerDevice != 28672) {
				t.Errorf("expected TP4 and a 28672 MiB reservation, got %+v", result)
			}
		})
	}
}
