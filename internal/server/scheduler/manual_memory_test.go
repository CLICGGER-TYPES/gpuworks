package scheduler

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/parallelism"
)

func TestManualGPUStartupEstimate(t *testing.T) {
	node := NodeSnapshot{UUID: "manual", DtypeSupported: true, DiskAvailBytes: 1 << 50,
		GPUs: []GPU{gpu(0, 64, true, 0), gpu(1, 32, true, 0)}}
	req := Request{AllowedGPUIndexes: []int{1, 0}, Consent: Consent{CardsChosen: true},
		WeightBytes: 72 * giB, ReserveBytes: 2 * giB, GPUMemUtil: .9}
	result := Schedule(req, node)
	if !result.OK || !result.Plan.EstimateOverBudget || result.Plan.PerGPUBytes != 38*giB ||
		result.Plan.EstimateBudgetBytes != 32*giB*9/10 || result.Plan.TP != 2 || !slices.Equal(result.Plan.GPUIndexes, []int{0, 1}) || result.Plan.ClaimBytes != 0 {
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
		{"held by another platform", func(r *Request, g *GPU) { g.HeldOutsidePlatform = true }, false},
		{"held", func(r *Request, g *GPU) { g.WholeGPUAllocated = true; g.AllocatedBytes = g.MemoryTotal }, false},
		{"unknown capacity", func(r *Request, g *GPU) { g.MemoryTotal = 0 }, false},
		{"shared by memory", func(r *Request, g *GPU) { g.SharedByMemory = true }, false},
		{"explicit full-card contract", func(r *Request, g *GPU) {
			r.ContractUsesFullCard = true
			r.EvaluateCandidate = func([]GPU) CandidateEvaluation { return CandidateEvaluation{GPUMemoryBytesPerDevice: 33 * giB} }
		}, false},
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

func TestManualGPUStartupGroupSize(t *testing.T) {
	node := NodeSnapshot{UUID: "worker", DtypeSupported: true, DiskAvailBytes: 1 << 50,
		GPUs: []GPU{gpu(0, 24, true, 0), gpu(1, 48, true, 0), gpu(2, 48, true, 0), gpu(3, 48, true, 0)}}
	base := Request{AllowedGPUIndexes: []int{3, 2, 1, 0}, Consent: Consent{CardsChosen: true}, WeightBytes: 200 * giB, ReserveBytes: 2 * giB, GPUMemUtil: .9}
	for _, tc := range []struct {
		name string
		spec parallelism.Spec
		need int64
	}{
		{"pipeline", parallelism.Spec{TP: 2, PP: 2}, 52},
		{"data", parallelism.Spec{TP: 2, DP: 2}, 102},
		{"unstated", parallelism.Spec{}, 52},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			req.Parallel = tc.spec
			res := Schedule(req, node)
			plan := res.Plan
			if !res.OK || plan == nil || !plan.EstimateOverBudget || plan.EstimateBudgetBytes != 24*giB*9/10 ||
				plan.PerGPUBytes != tc.need*giB || !slices.Equal(plan.GPUIndexes, []int{0, 1, 2, 3}) || res.Explain.Chosen != plan {
				t.Fatalf("plan=%+v explain=%+v", plan, res.Explain)
			}
			if !tc.spec.Stated() {
				rejected := res.Explain.Rejected
				if len(rejected) != 2 || rejected[0].TP != 1 || rejected[1].TP != 2 || rejected[0].Reason.Code == "" || rejected[1].Reason.Code == "" || res.Explain.Chosen.TP != 4 {
					t.Fatalf("explanation %+v", res.Explain)
				}
			}
		})
	}
	base.Parallel = parallelism.Spec{TP: 2}
	if r := Schedule(base, node); r.OK || !r.Message.ManualGPUSelection || r.Message.Params["gpus"] != 2 {
		t.Fatalf("picking a pair from a pool must still fit: %+v", r)
	}
}

func TestManualGPUStartupKeepsSleepingReservation(t *testing.T) {
	card := gpu(0, 32, true, 0)
	card.SleepingBytes = 8 * giB
	node := NodeSnapshot{UUID: "sleep", DtypeSupported: true, DiskAvailBytes: 1 << 50, GPUs: []GPU{card}}
	req := Request{AllowedGPUIndexes: []int{0}, Consent: Consent{CardsChosen: true}, ReserveBytes: 2 * giB, GPUMemUtil: .9}
	for _, weight := range []int64{16, 40} {
		req.WeightBytes = weight * giB
		if res := Schedule(req, node); res.OK || res.Message.Code != ReasonSleepResidueBlocksStartup || res.Message.ManualGPUSelection {
			t.Fatalf("sleeping residue with %d GiB of weights: %+v", weight, res)
		}
	}
}
