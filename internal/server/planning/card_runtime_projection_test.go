package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func runtimeNode(t *testing.T, st *store.Store, uuid, runtime string, cards ...store.GPU) *store.Node {
	t.Helper()
	node, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid)
	if err != nil {
		t.Fatal(err)
	}
	node.OS, node.Arch, node.RuntimeDriver = "linux", "amd64", runtime
	node.GPUs = cards
	return node
}

func metaxCard(index int) store.GPU {
	return store.GPU{Index: index, UUID: "gpu-mx", Vendor: "metax", Name: "MXC550", MemoryTotal: 64 << 30}
}

// Every projection of schedulable capacity asks the node, not the card alone.
func TestACardItsRuntimeDoesNotCarryIsNotCapacity(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "planning_card_runtime_projection"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	nerdctl := runtimeNode(t, st, "runtime-nerdctl", "nerdctl", metaxCard(0))
	if freeHealthyGPUs(nerdctl, nil, nil) != 0 {
		t.Fatal("free cards count a card the runtime does not carry")
	}
	if hasWorkingCard(nerdctl) {
		t.Fatal("a node whose runtime carries no card has a working card")
	}
	if selectedGPUCapacity(nerdctl, nil) != 0 {
		t.Fatal("capacity is read from a card the runtime does not carry")
	}
	if card := cardOf(nerdctl, nerdctl.GPUs[0]); !card.Unhealthy {
		t.Fatal("a card the runtime does not carry is counted as free")
	}
	refusal := CardRuntimeRefusal(nerdctl, nerdctl.GPUs[0])
	if refusal == nil || refusal.Code != scheduler.ReasonRuntimeUnsupported {
		t.Fatalf("refusal = %+v, want runtime_unsupported", refusal)
	}
	if refusal.Params["required_runtime"] != "docker" {
		t.Fatalf("refusal params = %v, want the runtime the vendor requires", refusal.Params)
	}

	docker := runtimeNode(t, st, "runtime-docker", "docker", metaxCard(0))
	if freeHealthyGPUs(docker, nil, nil) != 1 || !hasWorkingCard(docker) || selectedGPUCapacity(docker, nil) == 0 {
		t.Fatal("a card the runtime carries is not capacity")
	}
	if card := cardOf(docker, docker.GPUs[0]); card.Unhealthy {
		t.Fatal("a card the runtime carries is counted unhealthy")
	}
	if CardRuntimeRefusal(docker, docker.GPUs[0]) != nil {
		t.Fatal("a card the runtime carries is refused")
	}

	unreported := runtimeNode(t, st, "runtime-unreported", "", metaxCard(0))
	if r := CardRuntimeRefusal(unreported, unreported.GPUs[0]); r == nil || r.Code != scheduler.ReasonRuntimeUnreported {
		t.Fatalf("refusal = %+v, want runtime_unreported", r)
	}
}

// The snapshot a re-plan schedules from refuses the card by its runtime, so
// a path that does not run the target preflight cannot place work there and
// says why.
func TestNodeSnapshotRefusesACardItsRuntimeDoesNotCarry(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "planning_card_runtime_snapshot"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	node := runtimeNode(t, st, "snapshot-nerdctl", "nerdctl", metaxCard(0))
	snap := nodeSnapshot(st, node, true, "", ledgerView{})
	if len(snap.GPUs) != 1 {
		t.Fatalf("snapshot cards = %d, want one", len(snap.GPUs))
	}
	if snap.GPUs[0].Schedulable || snap.GPUs[0].RuntimeRefusal == nil {
		t.Fatalf("card = %+v, want it refused by its runtime", snap.GPUs[0])
	}
	req := scheduler.Request{WeightBytes: 8 << 30, HeadCount: 8, GPUMemUtil: 0.9}
	if res := scheduler.Schedule(req, snap); res.OK || res.Message.Code != scheduler.ReasonRuntimeUnsupported {
		t.Fatalf("schedule = %+v, want runtime_unsupported", res)
	}
}

// The picker keeps alternatives visible while marking a card the node's
// runtime cannot carry unavailable. The plan and the per-card preview use
// the same runtime refusal, without hiding the alternative card.
func TestGPUCandidatesMarkRuntimeRefusalAndKeepAlternatives(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "planning_card_runtime_candidates"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	nvidia := store.GPU{Index: 1, UUID: "gpu-nv", Vendor: "nvidia", Name: "H100", MemoryTotal: 80 << 30}
	node := runtimeNode(t, st, "mixed-nerdctl", "nerdctl", metaxCard(0), nvidia)
	model := &store.Model{ID: 1, Name: "small", WeightBytes: 1 << 30}
	out := (Input{Model: model, Node: node, Engine: deploy.EngineVLLM, Quick: deploy.LaunchConfig{GPUMemUtil: 0.9}}).Evaluate(st)
	if !out.Result.OK {
		t.Fatalf("plan = %+v, want the NVIDIA card to carry it", out.Result)
	}
	if len(out.GPUCandidates) != 2 {
		t.Fatalf("candidates = %+v, want both cards visible", out.GPUCandidates)
	}
	var refused, available *scheduler.GPUCandidate
	for i := range out.GPUCandidates {
		candidate := &out.GPUCandidates[i]
		if candidate.Index == 0 {
			refused = candidate
		}
		if candidate.Index == 1 {
			available = candidate
		}
	}
	if refused == nil || refused.Available || refused.Reason == nil || refused.Reason.Code != scheduler.ReasonRuntimeUnsupported {
		t.Fatalf("MetaX candidate = %+v, want runtime_unsupported", refused)
	}
	if available == nil || !available.Available {
		t.Fatalf("NVIDIA candidate = %+v, want available", available)
	}
}
