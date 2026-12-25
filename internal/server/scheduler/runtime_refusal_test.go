package scheduler

import "testing"

// A node whose runtime does not carry a card refuses it by that fact, before
// anything the card's own state could suggest and whatever the request
// consents to share.
func TestACardItsRuntimeDoesNotCarryIsRefusedByThat(t *testing.T) {
	refusal := &Reason{Code: ReasonRuntimeUnsupported, Params: map[string]any{"required_runtime": "docker"}}
	refused := GPU{Index: 0, MemoryTotal: 64 << 30, RuntimeRefusal: refusal}
	held := GPU{Index: 1, MemoryTotal: 64 << 30, HeldOutsidePlatform: true, ForeignBytes: 8 << 30, ForeignShareable: true}
	whole := Request{WeightBytes: 8 << 30, HeadCount: 8, GPUMemUtil: 0.9}
	partition := Request{WeightBytes: 8 << 30, HeadCount: 8, GPUMemUtil: 0.9, PerGPULimitBytes: 8 << 30}

	if refused.takesWorkFor(whole) {
		t.Fatal("a card the runtime does not carry takes whole-card work")
	}
	if refused.takesWorkFor(partition) {
		t.Fatal("a card the runtime does not carry takes a partition that could share a held card")
	}
	if got := noSchedulableGPUReason(whole, "node", []GPU{refused, held}); got.Code != ReasonRuntimeUnsupported {
		t.Fatalf("node reason = %+v, want the runtime named before the held card", got)
	}
	candidates := GPUCandidates(whole, NodeSnapshot{UUID: "node", DtypeSupported: true, GPUs: []GPU{refused}})
	if len(candidates) != 1 || candidates[0].Available || candidates[0].Reason == nil || candidates[0].Reason.Code != ReasonRuntimeUnsupported {
		t.Fatalf("candidates = %+v, want the card refused by its runtime", candidates)
	}
	if res := Schedule(whole, NodeSnapshot{UUID: "node", DtypeSupported: true, GPUs: []GPU{refused}}); res.OK || res.Message.Code != ReasonRuntimeUnsupported {
		t.Fatalf("schedule = %+v, want runtime_unsupported rather than a health reason", res)
	}
	// A card the runtime carries is judged as before.
	free := GPU{Index: 0, MemoryTotal: 64 << 30, Schedulable: true}
	if !free.takesWorkFor(whole) {
		t.Fatal("a carried card takes no work")
	}
	if res := Schedule(whole, NodeSnapshot{UUID: "node", DtypeSupported: true, GPUs: []GPU{free}}); !res.OK {
		t.Fatalf("schedule = %+v, want a plan on a carried card", res)
	}
}
