package seed

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// These tiers state no memory of their own, so admission rests on the estimate
// leaving the 188.8 GiB of Engram tables they keep in host memory off the
// cards. Counting them refused both two-card tiers on the cards they are
// written for.
func TestEngramHostTiersFitTheirCards(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "engram.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const gib = float64(1 << 30)
	for _, tc := range []struct {
		model, spec, card, cc string
		cardMiB               int64
		count                 int
		perGPUGiB             float64 // weights only
	}{
		{"deepseek-ai/deepseek-v4.1-flash-1017", "fp4-vllm-nvidia-b200-tp2", "NVIDIA B200", "10.0", 183359, 2, 143.2},
		{"deepseek-ai/deepseek-v4.1-flash-1017", "fp4-vllm-nvidia-b300-tp2", "NVIDIA B300", "10.3", 275040, 2, 143.2},
	} {
		t.Run(tc.model+"/"+tc.spec, func(t *testing.T) {
			model, spec := catalogSpec(t, tc.model, tc.spec)
			meta, err := json.Marshal(model.ModelConfig)
			if err != nil {
				t.Fatal(err)
			}
			node := &store.Node{UUID: "node", GPUVendor: "nvidia"}
			cards := make([]deploy.CardFacts, tc.count)
			for i := range cards {
				cards[i] = deploy.CardFacts{Name: tc.card, MemoryTotalBytes: tc.cardMiB << 20}
				node.GPUs = append(node.GPUs, store.GPU{Index: i, Name: tc.card, Vendor: "nvidia", ComputeCapability: tc.cc, MemoryTotal: tc.cardMiB << 20})
			}
			launch, err := deploy.Materialize(deploy.MaterializeInput{Engine: spec.Engine, TemplateArgs: spec.Args, Cards: cards})
			if err != nil {
				t.Fatal(err)
			}
			out := planning.Input{
				Model: &store.Model{Name: model.ModelID, Meta: string(meta), WeightBytes: spec.WeightBytes},
				Node:  node, Engine: spec.Engine, Quick: launch.Quick, PlacementResolver: spec.Placement.Resolver,
				RuntimeWeightBytes: spec.RuntimeWeightBytes,
				EngramInHostMemory: deploy.EngramTablesStatedInHostMemory(spec.Engine, spec.Args, nil),
			}.Evaluate(st)
			if !out.Result.OK {
				t.Fatalf("refused on %d x %s: %+v", tc.count, tc.card, out.Result.Explain.Rejected)
			}
			b := out.Breakdown
			got := float64(b.WeightBytes/int64(tc.count)+b.WeightPaddingBytesPerGPU-b.CPUOffloadBytesPerGPU) / gib
			if got < tc.perGPUGiB-0.1 || got > tc.perGPUGiB+0.1 {
				t.Errorf("weights %.1f GiB per GPU, want %.1f", got, tc.perGPUGiB)
			}
			if need := out.Result.Plan.PerGPUBytes; need != b.PerGPUBytes {
				t.Errorf("admission charged %d, the breakdown shows %d", need, b.PerGPUBytes)
			}
		})
	}
}
