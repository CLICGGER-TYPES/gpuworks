package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestAutomaticDPBreakdownMatchesExplicitParallelism(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node := &store.Node{UUID: "dp-breakdown"}
	for i := 0; i < 4; i++ {
		node.GPUs = append(node.GPUs, store.GPU{Index: i, MemoryTotal: 80 << 30, Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0"})
	}
	in := Input{Model: &store.Model{Name: "dp-model", WeightBytes: 8 << 30}, Node: node,
		Engine: deploy.EngineVLLM, Quick: deploy.LaunchConfig{GPUMemUtil: 0.9}, Parallel: parallelism.Spec{DP: 2}}
	auto := in.Evaluate(st)
	in.Parallel.TP = 1
	explicit := in.Evaluate(st)
	if !auto.Result.OK || !explicit.Result.OK {
		t.Fatalf("auto=%+v explicit=%+v", auto.Result, explicit.Result)
	}
	if auto.Breakdown.PerGPUBytes != explicit.Breakdown.PerGPUBytes {
		t.Fatalf("auto weight=%d explicit weight=%d", auto.Breakdown.PerGPUBytes, explicit.Breakdown.PerGPUBytes)
	}
}

// A failed evaluation has no Plan. The displayed shard count must still come
// from the group behind the refusal, including when TP was inferred from DP.
func TestRefusedDPBreakdownMatchesAdmission(t *testing.T) {
	st := foreignStore(t)
	node := &store.Node{UUID: "refused-dp"}
	var indexes []int
	for i := range 16 {
		indexes = append(indexes, i)
		node.GPUs = append(node.GPUs, store.GPU{Index: i, MemoryTotal: 64 << 30, Vendor: "ascend", ArchID: "910C"})
	}
	in := Input{Model: &store.Model{Name: "large", WeightBytes: 256 << 30}, Node: node,
		Engine: deploy.EngineVLLM, Quick: deploy.LaunchConfig{GPUMemUtil: 0.9}, Parallel: parallelism.Spec{DP: 4},
		PlacementResolver: `def resolve(gpu):
    if gpu.count != 16:
        return reject("requires 16 devices")
    return {"TP_SIZE": 4}`}
	for _, pinned := range [][]int{indexes, nil} {
		in.GPUIndexes = pinned
		out := in.Evaluate(st)
		b, reason := out.Breakdown, out.Result.Message
		if out.Result.OK || b.Fits || b.TensorParallel != 4 || reason.Params["gpus"] != 16 ||
			reason.Params["required_bytes"] != b.StartupFixedBytes || reason.Params["available_bytes"] != b.CapacityBytes {
			t.Fatalf("pinned=%v refusal=%+v breakdown=%+v", pinned, reason, b)
		}
	}
}

// The accepted shape can be a subset of a mixed node. Resolving again on
// the whole node or changing the automatic flag loses the memory contract.
func TestRefusedBreakdownUsesCandidateContractAndCapacity(t *testing.T) {
	st := foreignStore(t)
	node := &store.Node{UUID: "mixed"}
	for i, gib := range []int64{80, 64, 32, 32} {
		node.GPUs = append(node.GPUs, store.GPU{Index: i, MemoryTotal: gib << 30, Vendor: "ascend", ArchID: "910C"})
	}
	out := (Input{Model: &store.Model{Name: "tiered", WeightBytes: 400 << 30}, Node: node,
		Engine: deploy.EngineVLLM, Quick: deploy.LaunchConfig{GPUMemUtil: 0.9},
		PlacementResolver: `def resolve(gpu):
    if not gpu.automatic or gpu.count != 2:
        return reject("requires an automatic pair")
    return accept(gpu_memory_mib_per_device=65536)`}).Evaluate(st)
	b, reason := out.Breakdown, out.Result.Message
	if out.Result.OK || b.Fits || b.TensorParallel != 2 || b.RuntimeMemoryBytesPerGPU != 64<<30 ||
		reason.Params["required_bytes"] != b.StartupFixedBytes || reason.Params["available_bytes"] != b.CapacityBytes {
		t.Fatalf("refusal=%+v breakdown=%+v", reason, b)
	}
}
