package seed

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestH20PDRBundleAdmissionAccountsForBothModels(t *testing.T) {
	model, spec := catalogSpec(t, "deepseek-ai/deepseek-v4.1-flash-1017", "fp4-callable-h20-1p1d")
	if spec.Engine != "callable" || spec.PDMode != "" {
		t.Fatalf("bundle must be one ordinary callable instance: %+v", spec)
	}
	predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name}
	for _, name := range []string{"NVIDIA H20", "NVIDIA H20-3e"} {
		if !chipmatch.Evaluate(chipmatch.ReportedGPU(name, "nvidia", "sm_90", "9.0"), predicate).Matched {
			t.Fatalf("profile does not match %s", name)
		}
	}
	if chipmatch.Evaluate(chipmatch.ReportedGPU("NVIDIA H200", "nvidia", "sm_90", "9.0"), predicate).Matched {
		t.Fatal("the measured H20 profile must not claim H200 validation")
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "pdr.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	meta, err := json.Marshal(model.ModelConfig)
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{4, 8} {
		for _, mib := range []int64{139 << 10, 140 << 10, 143771} {
			t.Run(fmt.Sprintf("%dx%dMiB", count, mib), func(t *testing.T) {
				node := &store.Node{UUID: "pdr", GPUVendor: "nvidia"}
				indexes := make([]int, count)
				cards := make([]deploy.CardFacts, count)
				for i := range count {
					indexes[i] = i
					node.GPUs = append(node.GPUs, store.GPU{Index: i, Name: "NVIDIA H20-3e", Vendor: "nvidia",
						ComputeCapability: "9.0", MemoryTotal: mib << 20})
					cards[i] = deploy.CardFacts{Name: "NVIDIA H20-3e", MemoryTotalBytes: mib << 20}
				}
				paths, err := json.Marshal([]proto.PathUsage{{Kind: "models", AvailableBytes: 2 << 40}})
				if err != nil {
					t.Fatal(err)
				}
				node.PathUsage = string(paths)
				materialized, err := deploy.Materialize(deploy.MaterializeInput{Engine: spec.Engine, TemplateArgs: spec.Args, Cards: cards})
				if err != nil {
					t.Fatal(err)
				}
				out := (planning.Input{Model: &store.Model{Name: model.ModelID, Meta: string(meta), WeightBytes: spec.WeightBytes},
					Node: node, Engine: spec.Engine, Quick: materialized.Quick, GPUIndexes: indexes,
					PlacementResolver: spec.Placement.Resolver}).Evaluate(st)
				want := count == 8 && mib >= 140<<10
				if want && out.Placement.GPUMemoryMiBPerDevice != 126976 {
					t.Fatalf("per-GPU memory reservation: got %d MiB, want 126976", out.Placement.GPUMemoryMiBPerDevice)
				}
				if out.Result.OK != want {
					t.Fatalf("admitted=%v, want %v: %+v error=%v", out.Result.OK, want, out.Result, out.PlacementError)
				}
			})
		}
	}
}

func TestH20BundleRejectsEightGPUsPerNodeAcrossTwoNodes(t *testing.T) {
	_, spec := catalogSpec(t, "deepseek-ai/deepseek-v4.1-flash-1017", "fp4-callable-h20-1p1d")
	result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, placement.GPU{
		Count: 8, NNodes: 2, Vendor: "nvidia", MinMemoryGiB: 140,
	})
	if err != nil || result.Reason != "the P/D bundle requires exactly 8 GPUs on one node" {
		t.Fatalf("expected a single-node rejection, got %+v, err=%v", result, err)
	}
}
