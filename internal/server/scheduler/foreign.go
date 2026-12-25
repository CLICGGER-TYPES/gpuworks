package scheduler

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

// Sharing a card with processes outside the platform (ADR 0068).
//
// A card somebody else's workload holds takes no whole-card work: it is not
// free. A memory-limited partition asks for less than a card, though, and
// when the agent says how much the outside processes hold, what they leave
// - less a headroom, since their figure is a reading rather than a limit -
// is room the partition can be admitted against like any other claim.

// takesWorkFor is whether the card may host this request at all: a card no
// gate withholds (resolveGates) that takes work, or one held outside the
// platform that a partition may share by memory. A node whose runtime does
// not carry the card hosts nothing on it, whatever the request consents to.
func (g GPU) takesWorkFor(req Request) bool {
	if g.RuntimeRefusal != nil || g.withheld > 0 {
		return false
	}
	if g.Schedulable {
		return true
	}
	return g.sharesForeignWith(req)
}

// sharesForeignWith is whether this is a held card a partition request may
// share by memory, before the sleep rule.
func (g GPU) sharesForeignWith(req Request) bool {
	return g.ForeignShareable && req.PerGPULimitBytes > 0
}

// sharesForeignNow is whether placing on this card shares it with processes
// outside the platform whose memory is counted: a held card no gate
// withholds, that a partition may share by memory or that an operator
// enabled scheduling on. Both are avoided while a card free of such
// processes can take the request (ADR 0068).
func (g GPU) sharesForeignNow() bool {
	if !g.HeldOutsidePlatform || g.withheld > 0 || g.ForeignBytes <= 0 {
		return false
	}
	return g.ForeignShareable || g.Schedulable
}

// foreignHold is the memory a partition may not claim because processes
// outside the platform hold it: their figure and the headroom kept beside it.
func (g GPU) foreignHold() int64 {
	if g.ForeignBytes <= 0 {
		return 0
	}
	return g.ForeignBytes + max(g.ForeignHeadroomBytes, 0)
}

// sleeps is whether the deployment puts its engine to sleep.
func (r Request) sleeps() bool {
	return slices.Contains(r.Features, accelerator.FeatureEngineSleep)
}

// pinnedGPUs narrows the filters to the cards a pin names, so a verdict
// about "the node's cards" is about the ones the request may use. A pin
// that names none of the node's cards keeps them all: the planner then
// reports the count it could not meet.
func pinnedGPUs(gpus []GPU, req Request) []GPU {
	if len(req.AllowedGPUIndexes) == 0 {
		return gpus
	}
	if pinned := allowedGPUs(gpus, req.AllowedGPUIndexes); len(pinned) > 0 {
		return pinned
	}
	return gpus
}

// heldReason says why a card that does not take this request cannot: the
// gate that withholds it (gateRefusal), otherwise the holder outside the
// platform. gpus are the cards the verdict is about, which a gate's refusal
// may name.
func heldReason(req Request, node string, gpus []GPU, g GPU) Reason {
	if g.withheld > 0 {
		return gateRefusal(req, node, gpus, g)
	}
	return Reason{Code: ReasonGPUsHeldOutsidePlatform}
}

// ForeignReleaseRefusal explains a no-free-GPU refusal when releasing outside
// processes alone would make the same request fit. The trial changes a copy
// of the snapshot and keeps all claims made by platform deployments.
func ForeignReleaseRefusal(req Request, node NodeSnapshot) *Reason {
	if err := req.Validate(); err != nil {
		return nil
	}
	var released bool
	for i, g := range node.GPUs {
		if !g.BlockedByForeignUse || g.Index < 0 || g.unclaimed() <= 0 ||
			(len(req.AllowedGPUIndexes) > 0 && !slices.Contains(req.AllowedGPUIndexes, g.Index)) {
			continue
		}
		if !released {
			node.GPUs = slices.Clone(node.GPUs)
			released = true
		}
		g.Schedulable, g.HeldOutsidePlatform, g.ForeignShareable = true, false, false
		g.ForeignBytes, g.ForeignHeadroomBytes = 0, 0
		node.GPUs[i] = g
	}
	if !released {
		return nil
	}

	result := schedule(req, resolveGates(req, node))
	if !result.OK {
		return nil
	}
	var held []GPU
	for _, g := range selectGPUsByIndex(node.GPUs, result.Plan.GPUIndexes) {
		if g.BlockedByForeignUse && !g.HeldOutsidePlatform {
			held = append(held, g)
		}
	}
	if len(held) == 0 {
		return nil
	}
	return &Reason{Code: ReasonGPUsHeldOutsidePlatform, Params: cardListParams(held), cardsTaken: true}
}
