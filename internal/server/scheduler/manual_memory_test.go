package scheduler

import (
	"slices"
	"testing"
)

func TestManualGPUStartupEstimate(t *testing.T) {
	node := NodeSnapshot{UUID: "manual", DtypeSupported: true, DiskAvailBytes: 1 << 50,
		GPUs: []GPU{gpu(0, 64, true, 0), gpu(1, 32, true, 0)}}
	req := Request{AllowedGPUIndexes: []int{1, 0}, Consent: Consent{CardsChosen: true},
		WeightBytes: 72 * giB, ReserveBytes: 2 * giB, GPUMemUtil: .9}
	result := Schedule(req, node)
	if !result.OK || !result.Plan.EstimateOverBudget || result.Plan.PerGPUBytes != 38*giB ||
		result.Plan.TP != 2 || !slices.Equal(result.Plan.GPUIndexes, []int{0, 1}) || result.Plan.ClaimBytes != 0 {
		t.Fatalf("manual plan = %+v, refusal = %+v", result.Plan, result.Message)
	}
	req.WeightBytes = 4 * giB
	if result := Schedule(req, node); !result.OK || result.Plan.EstimateOverBudget {
		t.Fatalf("a fitting plan should have no warning: %+v", result)
	}
}

func TestManualGPUStartupKeepsHardLimits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*Request, *GPU)
		selectable bool
	}{
		{"echoed indexes", func(r *Request, g *GPU) { r.Consent.CardsChosen = false }, true},
		{"no card selection", func(r *Request, g *GPU) { r.AllowedGPUIndexes = nil }, true},
		{"unhealthy", func(r *Request, g *GPU) { g.Schedulable = false }, false},
		{"held", func(r *Request, g *GPU) { g.WholeGPUAllocated = true; g.AllocatedBytes = g.MemoryTotal }, false},
		{"sleeping residue", func(r *Request, g *GPU) { g.SleepingBytes = 8 * giB }, false},
		{"unknown capacity", func(r *Request, g *GPU) { g.MemoryTotal = 0 }, false},
		{"shared by memory", func(r *Request, g *GPU) { g.SharedByMemory = true }, false},
		{"explicit per-device contract", func(r *Request, g *GPU) {
			r.EvaluateCandidate = func([]GPU) CandidateEvaluation { return CandidateEvaluation{GPUMemoryBytesPerDevice: 33 * giB} }
		}, false},
		{"placement rejected", func(r *Request, g *GPU) {
			r.EvaluateCandidate = func([]GPU) CandidateEvaluation { return CandidateEvaluation{RejectionReason: "requires two devices"} }
		}, false},
		{"dGPU startup budget", func(r *Request, g *GPU) {
			r.PartitionBackend = "hami"
			g.PartitionBackends = []string{r.PartitionBackend}
			r.PerGPULimitBytes, r.DGPUStartupBudgetBytes = 8*giB, 7*giB
		}, false},
		{"dGPU capacity", func(r *Request, g *GPU) {
			r.PartitionBackend = "hami"
			g.PartitionBackends = []string{r.PartitionBackend}
			r.PerGPULimitBytes = 40 * giB
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{AllowedGPUIndexes: []int{0}, Consent: Consent{CardsChosen: true},
				WeightBytes: 40 * giB, ReserveBytes: 2 * giB, GPUMemUtil: .9}
			card := gpu(0, 32, true, 0)
			tc.change(&req, &card)
			res := Schedule(req, NodeSnapshot{UUID: "manual", DtypeSupported: true, DiskAvailBytes: 1 << 50, GPUs: []GPU{card}})
			if res.OK || res.Plan != nil || res.Message.Code == "" || res.Message.ManualGPUSelection != tc.selectable {
				t.Fatalf("unexpected plan=%+v message=%+v", res.Plan, res.Message)
			}
		})
	}
}
