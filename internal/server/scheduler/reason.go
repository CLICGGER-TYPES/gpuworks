package scheduler

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Reason constructors. Every rejection code's params are built in exactly one
// place: clients render them by name, so a param written at one call site and
// read at another is a contract rather than an implementation detail. Keeping the
// constructors here also keeps the two meanings of "insufficient" apart — not
// enough GPUs is a count, not enough memory per GPU is a shortfall — which the
// callers used to express with the same code and different param meanings.

func gib(bytes int64) string {
	return fmt.Sprintf("%.1f", float64(bytes)/(1<<30))
}

func reasonDGPUStartupBudget(required, budget, limit int64) Reason {
	return Reason{
		Code: ReasonDGPUStartupBudgetExceeded,
		Params: map[string]any{
			"required_gib": gib(required), "budget_gib": gib(budget), "quota_gib": gib(limit),
		},
		Message: fmt.Sprintf("estimated startup needs %s GiB per GPU, but the %s GiB dGPU slice gives it a %s GiB budget", gib(required), gib(limit), gib(budget)),
	}
}

// groupParams names a candidate group of gpus GPUs on this node: its size and
// the deployment's TP and PP that run on it. The group is TP × PP on one node
// (TP × PP ÷ nodes across nodes), so the size and the TP differ whenever PP or
// more nodes are involved; a reason that said "tp" for the size read TP 4 for
// a TP 2 × PP 2 draft.
func groupParams(req Request, gpus int) map[string]any {
	return map[string]any{"gpus": gpus, "tp": headTP(req, gpus), "pp": req.Parallel.Normalized().PP}
}

// reasonTPNotDivisible rejects a tensor-parallel size that cannot shard the
// model's attention heads.
func reasonTPNotDivisible(tp, headCount int) Reason {
	return Reason{Code: ReasonTPHeadCountNotDivisible, Params: map[string]any{"tp": tp, "head_count": headCount}}
}

// reasonInsufficientGPUs rejects tp because too few GPUs qualify. qualifies is a
// count; need is the per-GPU memory requirement the qualifier was measured
// against.
func reasonInsufficientGPUs(req Request, tp int, need int64, qualifies int) Reason {
	code := ReasonInsufficientEmptyGPUs
	if req.PerGPULimitBytes > 0 {
		code = ReasonInsufficientSharedGPUs
	}
	params := groupParams(req, tp)
	params["required_gib"], params["available"] = gib(need), qualifies
	return Reason{Code: code, Params: params}
}

// reasonMemoryShortfall reports that the qualifying GPUs offer less memory per
// card than this candidate needs. The numbers come from the admission check that
// failed — the requirement at this tp and the capacity of the binding card of
// the roomiest group (bindingUsableCapacity) — so the verdict and its figures
// cannot disagree.
//
// estimated says need is the weight-derived estimate, not a figure a catalog
// placement contract declared: only then can the template be the thing that
// is wrong about the memory (memoryContractHint).
func reasonMemoryShortfall(req Request, gpus []GPU, tp int, need int64, estimated bool) Reason {
	binding, count, ok := bindingUsableCapacity(req, gpus, tp)
	if !ok {
		// Nothing qualifies at all, which is the count problem, not a shortfall.
		return reasonInsufficientGPUs(req, tp, need, count)
	}
	available := binding.CapacityFor(req)
	// The requirement is what admission compared: on a GPU shared by memory
	// that is the claim, which can exceed need.
	required := binding.Claim(req, need)
	params := groupParams(req, tp)
	params["gpu_count"] = count
	params["required_bytes"], params["required_gib"] = required, gib(required)
	params["available_bytes"], params["available_gib"] = available, gib(available)
	params["gpu_memory_utilization"] = req.GPUMemUtil
	// A card hosting sleepers offers less than its utilization share; naming the
	// residue is what lets the reader reconcile the figure with the card's size.
	if binding.SleepingBytes > 0 {
		params["sleeping_bytes"] = binding.SleepingBytes
		params["sleeping_gib"] = gib(binding.SleepingBytes)
	}
	// So does a card shared with processes outside the platform: what they
	// hold and the headroom kept beside it are not on offer (GPU.foreignHold)
	// to a request whose capacity is the card's unclaimed memory. Whole-card
	// capacity is the engine's share of the card and never subtracted them.
	if binding.ForeignBytes > 0 && (req.PerGPULimitBytes > 0 || binding.SharedByMemory) {
		headroom := binding.foreignHold() - binding.ForeignBytes
		params["foreign_bytes"], params["foreign_gib"] = binding.ForeignBytes, gib(binding.ForeignBytes)
		// No headroom kept (the operator's policy) is no figure to state.
		if headroom > 0 {
			params["foreign_headroom_bytes"], params["foreign_headroom_gib"] = headroom, gib(headroom)
		}
	}
	if estimated && req.UtilizationIsShare && req.PerGPULimitBytes == 0 && !binding.SharedByMemory &&
		available < required && higherUtilizationCanFit(req, binding, required) {
		// The weight-derived startup estimate already includes sharded model and encoder weights.
		weights := required - reserveFor(req)
		params["card_bytes"], params["card_gib"] = binding.MemoryTotal, gib(binding.MemoryTotal)
		params["weights_bytes"], params["weights_gib"] = weights, gib(weights)
		weightsFit := weights <= available
		params["weights_fit"] = weightsFit
		cause := "Weights exceed the budget"
		if weightsFit {
			cause = "Weights fit but startup overhead exceeds the remaining budget"
		}
		return Reason{Code: ReasonGPUUtilizationTooLow, Params: params,
			Message: fmt.Sprintf("gpu_memory_utilization=%g allows %s GiB per GPU on a %s GiB card. Weights require %s GiB per GPU and total estimated startup requires %s GiB. %s. Increase gpu_memory_utilization and re-evaluate.", req.GPUMemUtil, gib(available), gib(binding.MemoryTotal), gib(weights), gib(required), cause)}
	}
	if estimated && memoryContractHint(req, binding, required) {
		params[ParamMemoryContractHint] = true
	}
	return Reason{Code: ReasonNoFit, Params: params}
}

func higherUtilizationCanFit(req Request, binding GPU, required int64) bool {
	ceiling := req.MaxGPUMemUtil
	if ceiling <= 0 {
		ceiling = 1
	}
	if req.GPUMemUtil >= ceiling {
		return false
	}
	current := reserveFor(req)
	req.GPUMemUtil = ceiling
	reserve := req.ReserveAtMax
	if reserve == 0 {
		reserve = reserveFor(req)
	}
	return required-current+reserve <= int64(float64(binding.MemoryTotal)*ceiling)
}

// ParamMemoryContractHint marks a no_fit reason whose figure is the
// weight-derived estimate and exceeds what an empty card could ever offer, so
// the refusal does not wait on anything: an engine that offloads weights to
// host memory or quantizes at load time uses less than that estimate, and its
// template can say so with a placement resolver's gpu_memory_mib_per_device
// (docs/reference/inference-catalog-spec.md). The server decides; clients only
// render the text.
const ParamMemoryContractHint = "memory_contract_hint"

// memoryContractHint reports that required, the estimate, is more than the
// card could hold with nothing else on it: the card's engine share for a
// whole-card request, its whole memory when it is shared by memory. A card
// that is merely busy never earns it, since the estimate is then not what
// refuses the request. A memory-limited request names its own limit, which no
// template contract replaces.
func memoryContractHint(req Request, binding GPU, required int64) bool {
	if req.PerGPULimitBytes > 0 {
		return false
	}
	ceiling := int64(float64(binding.MemoryTotal) * req.GPUMemUtil)
	if binding.SharedByMemory {
		ceiling = binding.MemoryTotal
	}
	return required > ceiling
}

// reasonSleepResidueBlocksStartup explains the distinct whole-GPU failure
// where the request itself fits the utilization capacity, but the engine cannot
// reserve that capacity while a sleeping instance still owns its residue.
func reasonSleepResidueBlocksStartup(req Request, g GPU, need int64) Reason {
	startup := g.startupReservation(req, need)
	available := g.MemoryTotal - g.SleepingBytes
	return Reason{Code: ReasonSleepResidueBlocksStartup, Params: map[string]any{
		"startup_bytes":          startup,
		"startup_gib":            gib(startup),
		"available_bytes":        available,
		"available_gib":          gib(available),
		"sleeping_bytes":         g.SleepingBytes,
		"sleeping_gib":           gib(g.SleepingBytes),
		"gpu_memory_utilization": req.GPUMemUtil,
	}}
}

// sleepResidueBlock returns a specific reason only when every card needed for
// this tensor-parallel candidate is blocked by the same startup reservation.
// Mixed failures remain the generic memory/count explanation.
func sleepResidueBlock(req Request, gpus []GPU, tp int, need int64) (Reason, bool) {
	if req.PerGPULimitBytes > 0 || tp <= 0 {
		return Reason{}, false
	}
	blocked := 0
	var first GPU
	for _, g := range gpus {
		if !g.QualifiesFor(req) || g.SleepingBytes <= 0 || g.CapacityFor(req) < need {
			continue
		}
		if g.startupReservation(req, need) <= g.MemoryTotal-g.SleepingBytes {
			continue
		}
		if blocked == 0 {
			first = g
		}
		blocked++
	}
	if blocked < tp {
		return Reason{}, false
	}
	return reasonSleepResidueBlocksStartup(req, first, need), true
}

// reasonPlacementRejected rejects a GPU group because the catalog's placement
// contract refused it.
func reasonPlacementRejected(detail string) Reason {
	return Reason{Code: ReasonPlacementRejected, Params: map[string]any{"detail": detail}}
}

// EnginePortsExhausted rejects a node on which every port of the engine port
// range [start, end] is held by an instance or a reported host listener.
func EnginePortsExhausted(node string, start, end int) Reason {
	return Reason{Code: ReasonEnginePortsExhausted, Params: map[string]any{"node": node, "start": start, "end": end}}
}

// EnginePortTaken rejects a node on which the API port the deployment's own
// command states is held by an instance or a reported host listener: the
// deployment runs on that port or not at all (deploy.RequestedAPIPort).
func EnginePortTaken(node string, port int) Reason {
	return Reason{Code: ReasonEnginePortTaken, Params: map[string]any{"node": node, "port": port}}
}

// ImageSourceForbidden is a node the pull source rules leave nothing to pull
// the image from.
func ImageSourceForbidden(node, image string) Reason {
	return Reason{Code: ReasonImageSourceForbidden, Params: map[string]any{"node": node, "image": image}}
}

// WeightsFetchForbidden is a node the pull source rules leave nowhere to
// download a model from.
func WeightsFetchForbidden(node, model string) Reason {
	return Reason{Code: ReasonWeightsFetchForbidden, Params: map[string]any{"node": node, "model": model}}
}

// ImageDeliveryFailed reports that an image the deployment waits to be
// delivered - a peer transfer or an archive URL, rather than a pull the node
// performs when it starts the container - failed on node. source and detail come
// from the image ledger row that recorded the failure; both are omitted when the
// row carries none, so the rendered text never shows a value nobody wrote.
func ImageDeliveryFailed(node, image, source, detail string) Reason {
	params := map[string]any{"node": node, "image": image}
	if s := strings.TrimSpace(source); s != "" {
		params["source"] = s
	}
	if d := strings.TrimSpace(detail); d != "" {
		params["detail"] = d
	}
	return Reason{Code: ReasonImageDeliveryFailed, Params: params}
}

// bindingUsableCapacity reports the card that limits the roomiest group of tp
// qualifying GPUs - the tp-th largest capacity - and how many GPUs qualify. That
// is how close the node comes to fitting: a tp=1 request the half-free card
// could nearly take must be described by that card, not by a full one beside
// it, or the message reads "0 GiB available" on a node with room to spare.
// ok is false when fewer than tp GPUs qualify, which is a count problem rather
// than a shortfall.
func bindingUsableCapacity(req Request, gpus []GPU, tp int) (GPU, int, bool) {
	qualifying := qualifyingByCapacity(req, gpus)
	if tp < 1 || len(qualifying) < tp {
		return GPU{}, len(qualifying), false
	}
	return qualifying[tp-1], len(qualifying), true
}

// qualifyingByCapacity is the GPUs that qualify for the request, roomiest
// first; equal capacities keep their order.
func qualifyingByCapacity(req Request, gpus []GPU) []GPU {
	qualifying := make([]GPU, 0, len(gpus))
	for _, gpu := range gpus {
		if gpu.QualifiesFor(req) {
			qualifying = append(qualifying, gpu)
		}
	}
	sort.SliceStable(qualifying, func(i, j int) bool {
		return qualifying[i].CapacityFor(req) > qualifying[j].CapacityFor(req)
	})
	return qualifying
}

// blockingReason explains why no candidate could be placed. The planner records
// one rejection per tensor-parallel option in the order it considered them, so
// the least demanding option — the one that needs the fewest GPUs per card and
// therefore the easiest to satisfy — carries the binding constraint. Reporting
// that rejection, instead of a separately derived verdict, is what keeps the
// message consistent with the decision that was actually made.
//
// An option the template's placement resolver refused is not a smaller version
// of the deployment but one the recipe never runs: on an eight-card node a
// recipe for exactly eight cards refuses two and four. When the resolver
// accepted some option, the binding constraint is among those it accepted
// (an eight-card set whose cards are too small, say), so they are reported
// first; the resolver's own refusal only when it accepted none.
func blockingReason(rejected []Rejected) Reason {
	if len(rejected) == 0 {
		// Unreachable while allowedTPs always yields at least one option; a bare
		// code beats inventing numbers for a verdict nobody computed.
		return Reason{Code: ReasonNoFit}
	}
	considered := make([]Rejected, 0, len(rejected))
	for _, r := range rejected {
		if r.Reason.Code != ReasonPlacementRejected {
			considered = append(considered, r)
		}
	}
	if len(considered) == 0 {
		considered = rejected
	}
	least := considered[0]
	for _, r := range considered[1:] {
		if r.TP < least.TP {
			least = r
		}
	}
	return least.Reason
}

// TargetLaunchRefusal converts a structured target capability error into the
// scheduler vocabulary; unrelated product or system errors remain untouched.
func TargetLaunchRefusal(err error) (*Reason, bool) {
	var product *messages.ProductError
	if !errors.As(err, &product) {
		return nil, false
	}
	if product.Code() == messages.ErrorLaunchFeaturesUnknown {
		reason := Reason{Code: ReasonLaunchFeaturesUnknown, Params: product.Params()}
		return &reason, true
	}
	if product.Code() == messages.ErrorAcceleratorDeviceSelectionRequired {
		reason := Reason{Code: ReasonAcceleratorDeviceSelectionRequired, Params: product.Params()}
		return &reason, true
	}
	if product.Code() == messages.ErrorPDImageUnsupported {
		return &Reason{Code: ReasonPDImageUnsupported, Params: product.Params()}, true
	}
	if product.Code() == messages.ErrorPDMooncakeImageUnsupported {
		return &Reason{Code: ReasonPDMooncakeImageUnsupported, Params: product.Params()}, true
	}
	if product.Code() == messages.ErrorDGPUQuotaImageUnsupported {
		return &Reason{Code: ReasonDGPUQuotaImageUnsupported, Params: product.Params()}, true
	}
	if product.Code() != messages.ErrorAcceleratorFeatureUnsupported {
		return nil, false
	}
	params := product.Params()
	feature, _ := params["feature"].(string)
	vendor, _ := params["vendor"].(string)
	reason := Reason{Code: ReasonAcceleratorFeatureUnsupported, Params: map[string]any{"vendor": vendor, "feature": feature}}
	return &reason, true
}
